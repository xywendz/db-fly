<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from "vue";
import {
  applySettings,
  DEFAULT_SETTINGS,
  FONT_OPTIONS,
  MONO_OPTIONS,
  THEME_OPTIONS,
  useSettings,
  type UISettings,
} from "@/stores/settings";
import * as api from "@/api/client";
import { openExternal } from "@/runtime";
import { useWorkspace } from "@/stores/workspace";
import type { LoginSession, SyncStatus } from "@/types/domain";
import Modal from "./ui/Modal.vue";
import Icon from "./ui/Icon.vue";

const props = defineProps<{ open: boolean }>();
const emit = defineEmits<{ (e: "close"): void; (e: "saved"): void }>();

const settings = useSettings();
const ws = useWorkspace();
const draft = ref<UISettings>({ ...settings.state });

// ---- GitHub 同步 ----
const syncStatus = ref<SyncStatus | null>(null);
const loginSession = ref<LoginSession | null>(null);
const gistId = ref("");
const syncPassword = ref("");
const storedPassword = ref("");
const showPassword = ref(false);
const syncBusy = ref(false);
let loginTimer = 0;

const syncStateText = computed(() => {
  switch (syncStatus.value?.state) {
    case "syncing": return "正在同步";
    case "error": return "同步失败，等待重试";
    case "login": return "等待 GitHub 授权";
    case "idle": return "已就绪";
    default: return "未登录";
  }
});

function errorMessage(e: unknown): string {
  return (e as { message?: string })?.message || String(e || "未知错误");
}

async function refreshSyncStatus() {
  try {
    const s = await api.syncStatus();
    syncStatus.value = s;
    gistId.value = s.gist_id || "";
    // 直接读取本机口令判断是否已设置，避免状态字段与凭证库不同步时误显示"未设置"。
    try {
      storedPassword.value = await api.syncPassword();
    } catch {
      storedPassword.value = "";
    }
    if (s.state === "login") {
      await pollLogin();
    } else {
      stopLoginPolling();
    }
  } catch {
    syncStatus.value = null;
  }
}

function stopLoginPolling() {
  if (loginTimer) window.clearInterval(loginTimer);
  loginTimer = 0;
}

async function pollLogin() {
  try {
    const session = await api.syncLoginPoll();
    loginSession.value = session;
    if (session.status === "success") {
      stopLoginPolling();
      loginSession.value = null; // 结束等待态，否则登录按钮会一直禁用
      ws.setStatus("GitHub 登录成功，同步已在后台启动", "ok");
      void refreshSyncStatus();
    } else if (session.status === "expired" || session.status === "denied") {
      stopLoginPolling();
      loginSession.value = null; // 允许重新发起授权
      ws.setStatus(session.status === "denied" ? "已拒绝 GitHub 授权" : "授权已过期，请重试", "warn");
      void refreshSyncStatus();
    }
  } catch {
    // pending 与限速都通过正常返回值表达，网络抖动时等待下一轮即可。
  }
}

async function startLogin() {
  try {
    loginSession.value = await api.syncLoginStart();
    void refreshSyncStatus();
    stopLoginPolling();
    loginTimer = window.setInterval(() => void pollLogin(), 2000);
  } catch (e) {
    ws.setStatus(errorMessage(e), "error");
  }
}

function cancelLogin() {
  stopLoginPolling();
  loginSession.value = null;
  void api.syncLoginCancel().catch(() => undefined);
  void refreshSyncStatus();
}

async function openVerifyUrl() {
  if (!loginSession.value) return;
  await openExternal(loginSession.value.verification_uri);
}

async function copyLoginCode() {
  if (!loginSession.value) return;
  try {
    await navigator.clipboard.writeText(loginSession.value.user_code);
    ws.setStatus("验证码已复制", "ok");
  } catch {
    ws.setStatus("复制失败，请手动输入", "warn");
  }
}

async function syncNow() {
  syncBusy.value = true;
  try {
    await api.syncNow();
    ws.setStatus("同步完成", "ok");
    void refreshSyncStatus();
  } catch (e) {
    ws.setStatus(errorMessage(e), "error");
  } finally {
    syncBusy.value = false;
  }
}

async function applyGistId() {
  syncBusy.value = true;
  try {
    await api.syncSetGistID(gistId.value.trim());
    ws.setStatus("已切换同步 Gist", "ok");
    void refreshSyncStatus();
  } catch (e) {
    ws.setStatus(errorMessage(e), "error");
  } finally {
    syncBusy.value = false;
  }
}

async function togglePasswordSync(enabled: boolean) {
  syncBusy.value = true;
  try {
    await api.syncSetPasswordSync(enabled);
    ws.setStatus(enabled ? "已开启连接密码同步" : "已关闭连接密码同步", "ok");
    void refreshSyncStatus();
  } catch (e) {
    ws.setStatus(errorMessage(e), "error");
    void refreshSyncStatus(); // 恢复复选框到后端真实状态
  } finally {
    syncBusy.value = false;
  }
}

function toggleShowPassword() {
  if (showPassword.value) {
    showPassword.value = false;
    syncPassword.value = "";
    return;
  }
  syncPassword.value = storedPassword.value;
  showPassword.value = true;
}

async function applySyncPassword() {
  if (!syncPassword.value) return;
  syncBusy.value = true;
  try {
    await api.syncSetPassword(syncPassword.value);
    storedPassword.value = syncPassword.value;
    syncPassword.value = "";
    showPassword.value = false;
    ws.setStatus("加密口令已设置", "ok");
    void refreshSyncStatus();
  } catch (e) {
    ws.setStatus(errorMessage(e), "error");
  } finally {
    syncBusy.value = false;
  }
}

async function clearSyncPassword() {
  if (!(await ws.confirm({
    title: "清除同步密码",
    message: "清除后 Gist 内容会改为明文上传，确定继续吗？",
    confirmText: "清除密码",
    danger: true,
  }))) return;
  syncBusy.value = true;
  try {
    await api.syncSetPassword("");
    storedPassword.value = "";
    syncPassword.value = "";
    showPassword.value = false;
    ws.setStatus("已清除加密口令", "ok");
    void refreshSyncStatus();
  } catch (e) {
    ws.setStatus(errorMessage(e), "error");
  } finally {
    syncBusy.value = false;
  }
}

async function logout() {
  if (!(await ws.confirm({
    title: "退出 GitHub 登录",
    message: "确定退出并停止同步吗？",
    confirmText: "退出登录",
    danger: true,
  }))) return;
  try {
    await api.syncLogout();
    ws.setStatus("已退出登录", "ok");
    void refreshSyncStatus();
  } catch (e) {
    ws.setStatus(errorMessage(e), "error");
  }
}

onBeforeUnmount(stopLoginPolling);

/** 编辑时即时预览；取消 / 关闭时恢复已保存的设置。 */
watch(draft, (v) => applySettings(v), { deep: true });
watch(
  () => props.open,
  (open) => {
    if (open) {
      draft.value = { ...settings.state };
      syncPassword.value = "";
      showPassword.value = false;
      void refreshSyncStatus();
    } else {
      applySettings(settings.state);
      stopLoginPolling();
    }
  },
);

function cancel() {
  applySettings(settings.state);
  emit("close");
}
function restoreDefaults() {
  draft.value = { ...DEFAULT_SETTINGS };
}

/** 后端偏好同步失败时静默降级（浏览器预览 / 无后端场景）。 */
async function syncBackend(next: UISettings) {
  try {
    const p = await api.listPreferences();
    await api.savePreferences({
      ...p,
      max_rows: next.pageSize,
      theme: next.theme,
      confirm_dangerous: next.confirmDangerous,
    });
  } catch {
    /* 忽略 */
  }
}

function save() {
  const next: UISettings = { ...draft.value };
  settings.replace(next);
  emit("saved");
  emit("close");
  void syncBackend(next);
}
</script>

<template>
  <Modal
    :open="open"
    title="设置"
    subtitle="外观、字体与数据浏览偏好 · 修改时即时预览"
    width="640px"
    :close-on-mask="false"
    @close="cancel"
  >
    <div class="col" style="gap: 18px">
      <section>
        <div class="section-title"><Icon name="sliders" :size="12" /> 外观</div>
        <div class="field">
          <label class="field-label">主题</label>
          <div class="theme-row">
            <button
              v-for="o in THEME_OPTIONS"
              :key="o.value"
              class="theme-card"
              :class="{ active: draft.theme === o.value }"
              @click="draft.theme = o.value"
            >
              <span class="swatch" :class="`sw-${o.value}`"></span>
              <span class="col" style="gap: 2px; align-items: flex-start">
                <strong>{{ o.label }}</strong>
                <small class="faint">{{ o.hint }}</small>
              </span>
              <Icon v-if="draft.theme === o.value" name="check" :size="14" class="theme-check" />
            </button>
          </div>
        </div>

        <div class="form-grid" style="margin-top: 12px">
          <div class="field">
            <label class="field-label">基础字号 <span class="badge badge-accent">{{ draft.fontSize }} px</span></label>
            <input v-model.number="draft.fontSize" type="range" min="12" max="20" step="1" />
            <span class="field-hint">作用于按钮、输入框、表格、标签等界面文字</span>
          </div>
          <div class="field">
            <label class="field-label">SQL 编辑器字号 <span class="badge badge-accent">{{ draft.codeFontSize }} px</span></label>
            <input v-model.number="draft.codeFontSize" type="range" min="11" max="20" step="1" />
            <span class="field-hint">仅影响 SQL 编辑区与行号</span>
          </div>
          <div class="field">
            <label class="field-label">界面字体</label>
            <select v-model="draft.fontFamily">
              <option v-for="o in FONT_OPTIONS" :key="o.value" :value="o.value">{{ o.label }}</option>
            </select>
          </div>
          <div class="field">
            <label class="field-label">等宽字体</label>
            <select v-model="draft.monoFamily">
              <option v-for="o in MONO_OPTIONS" :key="o.value" :value="o.value">{{ o.label }}</option>
            </select>
          </div>
          <div class="field">
            <label class="field-label">界面密度</label>
            <select v-model="draft.density">
              <option value="comfortable">舒适（默认间距）</option>
              <option value="compact">紧凑（一屏显示更多行）</option>
            </select>
          </div>
        </div>
      </section>

      <div class="divider-h"></div>

      <section>
        <div class="section-title"><Icon name="refresh" :size="12" /> GitHub 同步</div>
        <template v-if="syncStatus?.logged_in">
          <div class="sync-row">
            <span class="sync-label">账号</span>
            <strong>{{ syncStatus.login || "已登录" }}</strong>
          </div>
          <div class="sync-row">
            <span class="sync-label">状态</span>
            <span>{{ syncStateText }}</span>
            <span v-if="syncStatus.last_success_at" class="faint">
              · 最近成功 {{ syncStatus.last_success_at.replace("T", " ").slice(0, 19) }}
            </span>
          </div>
          <div v-if="syncStatus.last_error" class="sync-error">最近错误：{{ syncStatus.last_error }}</div>
          <div class="sync-row">
            <span class="sync-label">Gist ID</span>
            <input v-model="gistId" class="mono" placeholder="留空由系统自动发现" />
            <button class="btn btn-sm" :disabled="syncBusy" @click="applyGistId">应用</button>
          </div>
          <div class="sync-row">
            <span class="sync-label">加密口令</span>
            <input
              v-model="syncPassword"
              :type="showPassword ? 'text' : 'password'"
              autocomplete="new-password"
              class="mono"
              :placeholder="storedPassword ? '已设置，输入新口令可更换' : '未设置，输入任意内容启用加密'"
              @keyup.enter="applySyncPassword"
            />
            <button v-if="storedPassword" class="btn btn-sm" @click="toggleShowPassword">
              {{ showPassword ? "隐藏" : "查看" }}
            </button>
            <button class="btn btn-sm" :disabled="syncBusy || !syncPassword" @click="applySyncPassword">应用</button>
            <button v-if="storedPassword" class="btn btn-sm" :disabled="syncBusy" @click="clearSyncPassword">
              清除
            </button>
          </div>
          <div class="sync-row">
            <span class="sync-label">连接密码</span>
            <label class="check-line">
              <input
                type="checkbox"
                :checked="!!syncStatus.sync_passwords"
                :disabled="syncBusy"
                @change="togglePasswordSync(($event.target as HTMLInputElement).checked)"
              />
              同步连接密码（仅此项加密）
            </label>
          </div>
          <p class="field-hint">连接、分组与收藏脚本始终明文同步；只有连接密码用上面的口令加密后上传。口令无长度限制，只保存在本机凭证库。</p>
          <div class="sync-actions">
            <button class="btn btn-sm" :disabled="syncBusy" @click="syncNow">
              <Icon name="refresh" :size="13" /> 立即同步
            </button>
            <button class="btn btn-sm" @click="logout">退出登录</button>
          </div>
          <p class="field-hint">同步连接、分组、收藏脚本；查询历史与偏好不上传，连接密码仅在开启开关后加密上传。Gist 为私有，但 GitHub 的 gist 权限覆盖账号下所有 Gist。</p>
        </template>
        <template v-else>
          <p class="field-hint" style="margin: 0 0 8px">
            使用 GitHub 设备码授权，把连接与收藏同步到你的私有 Gist；连接密码可选加密同步，查询历史始终留在本机。
          </p>
          <div v-if="syncStatus?.last_error" class="sync-error">最近错误：{{ syncStatus.last_error }}</div>
          <button class="btn btn-primary btn-sm" :disabled="loginSession?.status === 'pending'" @click="startLogin">
            使用 GitHub 登录
          </button>
        </template>
        <div v-if="loginSession && loginSession.status === 'pending'" class="login-box">
          <div class="login-box__code">{{ loginSession.user_code }}</div>
          <div class="login-box__actions">
            <button class="btn btn-sm" @click="openVerifyUrl"><Icon name="link" :size="13" /> 打开授权页面</button>
            <button class="btn btn-sm" @click="copyLoginCode"><Icon name="copy" :size="13" /> 复制验证码</button>
            <button class="btn btn-sm" @click="cancelLogin">取消</button>
          </div>
          <p class="field-hint">正在等待授权，完成后会自动关闭；授权码有效期 15 分钟。</p>
        </div>
      </section>

      <div class="divider-h"></div>

      <section>
        <div class="section-title"><Icon name="database" :size="12" /> 数据与操作</div>
        <div class="form-grid">
          <div class="field">
            <label class="field-label">数据页每页行数</label>
            <input v-model.number="draft.pageSize" type="number" min="10" max="5000" step="10" />
            <span class="field-hint">10 – 5000，同时同步为查询的默认 max_rows</span>
          </div>
          <div class="field">
            <label class="field-label">危险操作</label>
            <label class="check-line" style="padding-top: 6px">
              <input v-model="draft.confirmDangerous" type="checkbox" /> 删除 / 截断前二次确认
            </label>
            <span class="field-hint">关闭后危险操作将直接执行，请谨慎使用</span>
          </div>
        </div>
      </section>

      <div class="alert alert-info">
        <Icon name="info" :size="14" />
        <span class="grow">设置保存在本机，修改时即时预览，保存后立即生效；分页大小、主题与确认策略会同步到应用配置。</span>
      </div>
    </div>

    <template #footer>
      <button class="btn" @click="restoreDefaults"><Icon name="refresh" :size="13" /> 恢复默认</button>
      <span class="grow"></span>
      <button class="btn" @click="cancel">取消</button>
      <button class="btn btn-primary" @click="save"><Icon name="save" :size="13" /> 保存设置</button>
    </template>
  </Modal>
</template>

<style scoped>
.theme-row { display: grid; grid-template-columns: repeat(3, minmax(0, 1fr)); gap: 8px; }
.theme-card {
  display: flex; align-items: center; gap: 9px; position: relative;
  padding: 9px; text-align: left; border: 1px solid var(--border);
  border-radius: var(--radius); background: var(--surface-2); color: var(--text); cursor: pointer;
}
.theme-card:hover { border-color: var(--border-strong); }
.theme-card.active { border-color: var(--accent); background: var(--accent-soft); }
.theme-card strong { font-size: var(--fs-sm); }
.theme-card small { font-size: var(--fs-xxs); }
.swatch { width: 22px; height: 22px; border-radius: 6px; flex-shrink: 0; border: 1px solid var(--border-strong); }
.sw-dark { background: linear-gradient(135deg, #171a24 50%, #7c6cff 50%); }
.sw-light { background: linear-gradient(135deg, #ffffff 50%, #5b4bd6 50%); }
.sw-midnight { background: linear-gradient(135deg, #0e1424 50%, #4dd0e1 50%); }
.theme-check { color: var(--accent-hover); flex-shrink: 0; }
input[type="range"] { padding: 0; border: 0; background: transparent; accent-color: var(--accent); cursor: pointer; width: 100%; }
input[type="range"]:focus { box-shadow: none; }
section { min-width: 0; }
.sync-row { display: flex; align-items: center; gap: 8px; padding: 4px 0; font-size: var(--fs-xs); }
.sync-row input { flex: 1; min-width: 0; }
.sync-label { width: 72px; flex-shrink: 0; color: var(--text-dim); }
.sync-error { padding: 5px 0; color: var(--danger); font-size: var(--fs-xxs); word-break: break-all; }
.sync-actions { display: flex; gap: 8px; padding-top: 8px; }
.login-box {
  margin-top: 10px; padding: 10px 12px; border: 1px dashed var(--accent);
  border-radius: var(--radius-sm); background: var(--accent-soft);
}
.login-box__code { font-size: 20px; font-weight: 700; letter-spacing: .12em; text-align: center; margin-bottom: 8px; }
.login-box__actions { display: flex; flex-wrap: wrap; gap: 8px; justify-content: center; }
</style>
