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
import type { AppInfo, LoginSession, SyncStatus } from "@/types/domain";
import Modal from "./ui/Modal.vue";
import Icon from "./ui/Icon.vue";
import AboutContent from "./AboutContent.vue";
import { useUpdate } from "@/stores/update";

const props = defineProps<{ open: boolean }>();
const emit = defineEmits<{ (e: "close"): void; (e: "saved"): void }>();

const settings = useSettings();
const ws = useWorkspace();
const update = useUpdate();
const draft = ref<UISettings>({ ...settings.state });
// 设置分组切换仅影响可见性，草稿与同步状态常驻组件，不会因切换而丢失。
type SettingsTab = "appearance" | "sync" | "data" | "update" | "about";
const TABS: { id: SettingsTab; label: string; icon: string }[] = [
  { id: "appearance", label: "外观", icon: "sliders" },
  { id: "sync", label: "GitHub 同步", icon: "refresh" },
  { id: "data", label: "数据与操作", icon: "database" },
  { id: "update", label: "更新", icon: "download" },
  { id: "about", label: "关于", icon: "info" },
];
const TAB_FIELDS: Record<SettingsTab, (keyof UISettings)[]> = {
  appearance: ["theme", "fontSize", "fontFamily", "monoFamily", "codeFontSize", "density"],
  sync: [],
  data: ["pageSize", "confirmDangerous"],
  update: [],
  about: [],
};
const activeTab = ref<SettingsTab>("appearance");
const contentEl = ref<HTMLElement | null>(null);
/** 打开设置时的快照：用于逐组标记未保存更改，并可一键还原。 */
const baseline = ref("");
const dirty = computed(() => !!baseline.value && JSON.stringify(draft.value) !== baseline.value);
const dirtyTabs = computed(() => {
  const out = new Set<SettingsTab>();
  if (!baseline.value) return out;
  let base: UISettings;
  try {
    base = JSON.parse(baseline.value) as UISettings;
  } catch {
    return out;
  }
  for (const tab of TABS) {
    if (TAB_FIELDS[tab.id].some((key) => JSON.stringify(draft.value[key]) !== JSON.stringify(base[key]))) {
      out.add(tab.id);
    }
  }
  return out;
});
watch(activeTab, () => {
  if (contentEl.value) contentEl.value.scrollTop = 0;
});
// 托盘「检查更新」→ 后端唤起窗口 → App 打开设置页 → 这里切到「更新」分组。
// 用递增计数而不是布尔值：重复点击托盘也能重新切回来。
watch(
  () => update.requestSeq,
  (seq) => { if (seq > 0) activeTab.value = "update"; },
);
function revert() {
  if (!baseline.value) return;
  try {
    draft.value = { ...(JSON.parse(baseline.value) as UISettings) };
  } catch {
    /* 快照异常时保持现状 */
  }
}

// 说明统一收进「?」：鼠标移入即显示，浮层挂在 body 上，不受滚动区裁切。
const tip = ref<{ text: string; x: number; y: number } | null>(null);
function updateTip(e: Event) {
  const el = (e.target as HTMLElement | null)?.closest?.(".tip") as HTMLElement | null;
  if (!el) {
    tip.value = null;
    return;
  }
  const rect = el.getBoundingClientRect();
  const half = 150;
  tip.value = {
    text: el.dataset.tip || "",
    x: Math.min(Math.max(rect.left + rect.width / 2, half + 8), window.innerWidth - half - 8),
    y: rect.top,
  };
}
function hideTip() {
  tip.value = null;
}

// ---- 关于 / 更新（与关于弹窗共用 AboutContent，避免两套内容漂移）----
const appInfo = ref<AppInfo | null>(null);
const infoError = ref("");
async function refreshAppInfo() {
  infoError.value = "";
  appInfo.value = null;
  try {
    appInfo.value = await api.info();
  } catch {
    infoError.value = "无法获取运行时信息";
  }
}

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
    case "error": return rateLimited.value ? "等待限流恢复" : "同步失败，等待重试";
    case "login": return "等待 GitHub 授权";
    case "idle": return "已就绪";
    default: return "未登录";
  }
});

// GitHub 限流窗口：后端在该时间点之前不会发起任何请求，界面同步禁用「立即同步」。
const rateLimitedUntil = computed(() => {
  const raw = syncStatus.value?.rate_limited_until;
  if (!raw) return null;
  const at = new Date(raw);
  return Number.isNaN(at.getTime()) || at.getTime() <= Date.now() ? null : at;
});
const rateLimited = computed(() => rateLimitedUntil.value !== null);
const rateLimitText = computed(() => {
  const at = rateLimitedUntil.value;
  if (!at) return "";
  const pad = (n: number) => String(n).padStart(2, "0");
  return `${pad(at.getMonth() + 1)}-${pad(at.getDate())} ${pad(at.getHours())}:${pad(at.getMinutes())}`;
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

onBeforeUnmount(() => {
  stopLoginPolling();
  tip.value = null;
});

/** 编辑时即时预览；取消 / 关闭时恢复已保存的设置。 */
watch(draft, (v) => applySettings(v), { deep: true });
watch(
  () => props.open,
  (open) => {
    if (open) {
      baseline.value = JSON.stringify(settings.state);
      draft.value = { ...settings.state };
      syncPassword.value = "";
      showPassword.value = false;
      void refreshAppInfo();
      void refreshSyncStatus();
    } else {
      applySettings(settings.state);
      stopLoginPolling();
      tip.value = null;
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
  baseline.value = JSON.stringify(next);
  emit("saved");
  emit("close");
  void syncBackend(next);
}
</script>

<template>
  <Modal
    :open="open"
    title="设置"
    subtitle="按分组浏览；外观与数据偏好点保存生效，同步相关开关即时生效"
    width="820px"
    body-class="settings-body"
    :close-on-mask="false"
    @close="cancel"
  >
    <div class="settings" @mouseover="updateTip" @mouseout="updateTip" @focusin="updateTip" @focusout="hideTip">
      <nav class="settings__nav">
        <div class="settings__nav-title">设置分组</div>
        <button
          v-for="tab in TABS"
          :key="tab.id"
          class="settings__tab"
          :class="{ 'settings__tab--active': activeTab === tab.id }"
          @click="activeTab = tab.id"
        >
          <span class="settings__tab-icon"><Icon :name="tab.icon" :size="14" /></span>
          <span class="settings__tab-label">{{ tab.label }}</span>
          <span
            v-if="tab.id === 'sync' && syncStatus?.last_error"
            class="settings__dot settings__dot--danger"
            title="同步有错误"
          />
          <span v-else-if="dirtyTabs.has(tab.id)" class="settings__dot" title="有未保存的更改" />
        </button>
        <div class="settings__nav-foot">
          <Icon name="info" :size="12" />
          <span>外观与数据偏好点保存生效；同步开关即时生效</span>
        </div>
      </nav>

      <div ref="contentEl" class="settings__content">
        <section v-show="activeTab === 'appearance'" class="pane">
          <header class="pane__head">
            <h3>外观</h3>
            <p>主题、字体与编辑器字号，修改时即时预览，点保存后写入配置。</p>
          </header>

          <div class="card">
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
          </div>

          <div class="card">
            <div class="field-row">
              <div class="field">
                <label class="field-label">基础字号 <span class="badge badge-accent">{{ draft.fontSize }} px</span><span class="tip" tabindex="0" data-tip="作用于按钮、输入框、表格、标签等界面文字">?</span></label>
                <input v-model.number="draft.fontSize" type="range" min="12" max="20" step="1" />
              </div>
              <div class="field">
                <label class="field-label">SQL 编辑器字号 <span class="badge badge-accent">{{ draft.codeFontSize }} px</span><span class="tip" tabindex="0" data-tip="仅影响 SQL 编辑区与行号">?</span></label>
                <input v-model.number="draft.codeFontSize" type="range" min="11" max="20" step="1" />
              </div>
            </div>
            <div class="field-row">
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

        <section v-show="activeTab === 'sync'" class="pane">
          <header class="pane__head">
            <h3>GitHub 同步</h3>
            <p>连接、分组与收藏脚本同步到私有 Gist；查询历史与偏好不上传。打开软件时向服务端检查一次，本地数据改动后自动同步，也可随时「立即同步」。</p>
          </header>

          <div class="card">
            <div class="card__head">
              <h4>账号</h4>
              <span class="chip" :class="{ 'chip--success': syncStatus?.logged_in }">
                {{ syncStatus?.logged_in ? "已登录" : "未登录" }}
              </span>
            </div>
            <template v-if="syncStatus?.logged_in">
              <div class="kv">
                <span class="dim">账号</span>
                <span class="mono">{{ syncStatus.login || "已登录" }}</span>
              </div>
              <div class="kv">
                <span class="dim">状态</span>
                <span>{{ syncStateText }}</span>
                <span v-if="syncStatus.last_success_at" class="faint">
                  · 最近成功 {{ syncStatus.last_success_at.replace("T", " ").slice(0, 19) }}
                </span>
              </div>
              <div v-if="rateLimited" class="sync-limit">
                <Icon name="clock" :size="13" />
                <span class="grow">
                  GitHub API 已触发限流，将在 {{ rateLimitText }} 自动恢复；恢复前不再发起请求，
                  也可在 GitHub 设置中查看配额，或稍后手动同步。
                </span>
              </div>
              <p v-if="syncStatus.last_error && !rateLimited" class="sync-error">最近错误：{{ syncStatus.last_error }}</p>
              <div class="field">
                <label class="field-label">Gist ID<span class="tip" tabindex="0" data-tip="留空由系统自动发现；换设备或切换 Gist 时手动指定。">?</span></label>
                <div class="input-row">
                  <input v-model="gistId" class="mono" placeholder="留空由系统自动发现" />
                  <button class="btn btn-sm" :disabled="syncBusy" @click="applyGistId">应用</button>
                </div>
              </div>
              <div class="sync-actions">
                <button
                  class="btn btn-sm"
                  :disabled="syncBusy || rateLimited"
                  :title="rateLimited ? `GitHub API 限流中，${rateLimitText} 后自动恢复` : ''"
                  @click="syncNow"
                >
                  <Icon name="refresh" :size="13" /> {{ rateLimited ? "限流中" : "立即同步" }}
                </button>
                <button class="btn btn-sm" @click="logout">退出登录</button>
              </div>
            </template>
            <template v-else>
              <p v-if="syncStatus?.last_error" class="sync-error">最近错误：{{ syncStatus.last_error }}</p>
              <div class="row" style="gap: 8px">
                <button class="btn btn-primary btn-sm" :disabled="loginSession?.status === 'pending'" @click="startLogin">
                  使用 GitHub 登录
                </button>
                <span class="tip" tabindex="0" data-tip="使用 GitHub 设备码授权，把连接与收藏同步到你的私有 Gist；连接密码可选加密同步，查询历史始终留在本机。">?</span>
              </div>
            </template>
            <div v-if="loginSession && loginSession.status === 'pending'" class="login-box">
              <div class="login-box__code">{{ loginSession.user_code }}</div>
              <div class="login-box__actions">
                <button class="btn btn-sm" @click="openVerifyUrl"><Icon name="link" :size="13" /> 打开授权页面</button>
                <button class="btn btn-sm" @click="copyLoginCode"><Icon name="copy" :size="13" /> 复制验证码</button>
                <button class="btn btn-sm" @click="cancelLogin">取消</button>
                <span class="tip" tabindex="0" data-tip="正在等待授权，完成后会自动关闭；授权码有效期 15 分钟。">?</span>
              </div>
            </div>
          </div>

          <div class="card">
            <div class="card__head">
              <h4>凭证同步</h4>
              <span class="chip" :class="{ 'chip--accent': storedPassword }">
                {{ storedPassword ? "口令已设置" : "口令未设置" }}
              </span>
            </div>
            <div class="sync-row">
              <span class="sync-label">加密口令<span class="tip" tabindex="0" data-tip="连接、分组与收藏脚本始终明文同步；只有连接密码用上面的口令加密后上传。口令无长度限制，只保存在本机凭证库。">?</span></span>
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
              <span class="sync-label">连接密码<span class="tip" tabindex="0" data-tip="同步连接、分组、收藏脚本；查询历史与偏好不上传，连接密码仅在开启开关后加密上传。Gist 为私有，但 GitHub 的 gist 权限覆盖账号下所有 Gist。">?</span></span>
              <label class="check-line">
                <input
                  type="checkbox"
                  :checked="!!syncStatus?.sync_passwords"
                  :disabled="syncBusy"
                  @change="togglePasswordSync(($event.target as HTMLInputElement).checked)"
                />
                同步连接密码（仅此项加密）
              </label>
            </div>
          </div>
        </section>

        <section v-show="activeTab === 'data'" class="pane">
          <header class="pane__head">
            <h3>数据与操作</h3>
            <p>数据浏览的分页大小与危险操作的确认策略。</p>
          </header>

          <div class="card">
            <div class="field-row">
              <div class="field">
                <label class="field-label">数据页每页行数<span class="tip" tabindex="0" data-tip="10 – 5000，同时同步为查询的默认 max_rows">?</span></label>
                <input v-model.number="draft.pageSize" type="number" min="10" max="5000" step="10" />
              </div>
              <div class="field">
                <label class="field-label">危险操作<span class="tip" tabindex="0" data-tip="关闭后危险操作将直接执行，请谨慎使用">?</span></label>
                <label class="check-line">
                  <input v-model="draft.confirmDangerous" type="checkbox" /> 删除 / 截断前二次确认
                </label>
              </div>
            </div>
          </div>
        </section>

        <section v-show="activeTab === 'update'" class="pane">
          <header class="pane__head">
            <h3>更新</h3>
            <p>检查 GitHub Release 上的新版本；进度就地显示在下方，不弹出新窗口。下载校验完成后自动替换程序并重启，关闭本页不会中断。</p>
          </header>
          <AboutContent :info="appInfo" :error="infoError" :show-hero="false" :show-info="false" :show-update="true" />
        </section>

        <section v-show="activeTab === 'about'" class="pane">
          <header class="pane__head">
            <h3>关于</h3>
            <p>当前版本、运行目录与仓库地址。</p>
          </header>
          <AboutContent :info="appInfo" :error="infoError" :show-update="false" />
        </section>
      </div>
    </div>

    <template #footer>
      <template v-if="activeTab === 'about' || activeTab === 'update'">
        <span class="grow"></span>
        <button class="btn" @click="cancel">关闭</button>
      </template>
      <template v-else>
        <span v-if="dirty" class="foot-hint">有未保存的更改</span>
        <button v-if="dirty" class="btn btn-sm" @click="revert">还原</button>
        <button class="btn btn-sm" @click="restoreDefaults"><Icon name="refresh" :size="13" /> 恢复默认</button>
        <span class="grow"></span>
        <button class="btn" @click="cancel">取消</button>
        <button class="btn btn-primary" :disabled="!dirty" @click="save"><Icon name="save" :size="13" /> 保存设置</button>
      </template>
    </template>
  </Modal>

  <Teleport to="body">
    <div
      v-if="tip"
      class="settings-tip"
      :style="{ left: `${tip.x}px`, top: `${tip.y}px` }"
    >{{ tip.text }}</div>
  </Teleport>
</template>

<style scoped>
/* Modal 默认给内容区加了内边距并整体滚动；设置页要「左栏固定 + 右栏滚动」。 */
:global(.modal-body.settings-body) { display: flex; padding: 0; overflow: hidden; }

.settings { display: flex; flex: 1; min-width: 0; height: min(560px, calc(100vh - 240px)); min-height: 380px; }
.settings__nav {
  display: flex; flex-direction: column; gap: 4px; width: 176px; flex-shrink: 0;
  padding: 14px 10px 12px; border-right: 1px solid var(--border); background: var(--surface-2);
}
.settings__nav-title {
  padding: 0 10px 10px; font-size: var(--fs-xxs); font-weight: 700;
  letter-spacing: .12em; color: var(--text-faint);
}
.settings__tab {
  position: relative; display: flex; align-items: center; gap: 10px; height: 40px;
  padding: 0 10px; border: 1px solid transparent; border-radius: var(--radius-sm);
  background: transparent; color: var(--text-dim); font-size: var(--fs-xs); text-align: left;
  transition: background .14s ease, color .14s ease, border-color .14s ease;
}
.settings__tab::before {
  content: ""; position: absolute; left: -10px; top: 8px; bottom: 8px; width: 3px;
  border-radius: 0 3px 3px 0; background: transparent;
}
.settings__tab:hover { background: var(--surface-3); color: var(--text); }
.settings__tab--active, .settings__tab--active:hover {
  background: var(--accent-soft); border-color: var(--accent); color: var(--accent-hover); font-weight: 600;
}
.settings__tab--active::before { background: var(--accent); }
.settings__tab-icon {
  display: inline-flex; align-items: center; justify-content: center;
  width: 24px; height: 24px; flex-shrink: 0; border-radius: 7px;
  background: var(--surface-3); color: var(--text-dim);
}
.settings__tab--active .settings__tab-icon { background: var(--accent); color: var(--accent-contrast); }
.settings__tab-label { flex: 1; min-width: 0; }
.settings__dot { width: 6px; height: 6px; border-radius: 50%; background: var(--accent); flex-shrink: 0; }
.settings__dot--danger { background: var(--danger); }
.settings__nav-foot {
  display: flex; gap: 6px; margin-top: auto; padding: 10px 8px 0;
  border-top: 1px solid var(--border); color: var(--text-faint);
  font-size: var(--fs-xxs); line-height: 1.5;
}
.settings__nav-foot svg { flex-shrink: 0; margin-top: 1px; }
.settings__content { flex: 1; min-width: 0; overflow-y: auto; padding: 16px 18px 20px; }
.pane { display: flex; flex-direction: column; gap: 14px; }
.pane__head h3 { margin: 0; font-size: var(--fs-sm); font-weight: 600; }
.pane__head p { margin: 4px 0 0; font-size: var(--fs-xxs); line-height: 1.5; color: var(--text-faint); }
.card {
  display: flex; flex-direction: column; gap: 11px; padding: 13px 14px;
  border: 1px solid var(--border); border-radius: var(--radius); background: var(--surface-2);
}
.card__head { display: flex; align-items: center; gap: 8px; }
.card__head h4 { margin: 0; flex: 1; min-width: 0; font-size: var(--fs-xs); font-weight: 600; }
.field-row { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 12px; }
.input-row { display: flex; gap: 7px; }
.input-row > input { flex: 1; min-width: 0; }
.kv { display: flex; align-items: center; gap: 10px; font-size: var(--fs-xs); min-width: 0; }
.kv > span:first-child { width: 76px; flex-shrink: 0; }
.chip {
  padding: 2px 8px; border: 1px solid var(--border); border-radius: 999px;
  font-size: var(--fs-xxs); color: var(--text-dim); white-space: nowrap;
}
.chip--success { border-color: var(--ok); color: var(--ok); }
.chip--accent { border-color: var(--accent); color: var(--accent-hover); }
.foot-hint { margin-right: auto; font-size: var(--fs-xxs); color: var(--warn); }
.tip {
  display: inline-flex; align-items: center; justify-content: center;
  width: 15px; height: 15px; margin-left: 5px; border-radius: 50%;
  border: 1px solid var(--border-strong); color: var(--text-faint);
  font-size: 10px; font-weight: 700; line-height: 1; cursor: help;
  vertical-align: middle; flex-shrink: 0; outline: none;
}
.tip:hover, .tip:focus { color: var(--accent-hover); border-color: var(--accent); background: var(--accent-soft); }
.settings-tip {
  position: fixed; z-index: 300; transform: translate(-50%, calc(-100% - 10px));
  max-width: 300px; padding: 8px 10px; border: 1px solid var(--border-strong);
  border-radius: var(--radius-sm); background: var(--surface-2); color: var(--text);
  box-shadow: var(--shadow); font-size: var(--fs-xs); line-height: 1.55;
  white-space: normal; pointer-events: none;
}
.theme-row { display: grid; grid-template-columns: repeat(3, minmax(0, 1fr)); gap: 8px; }
.theme-card {
  display: flex; align-items: center; gap: 9px; position: relative;
  padding: 9px; text-align: left; border: 1px solid var(--border);
  border-radius: var(--radius); background: var(--surface-3); color: var(--text); cursor: pointer;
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
input[type="range"]::-webkit-slider-runnable-track { height: 4px; border-radius: 999px; background: var(--surface-3); }
input[type="range"]::-webkit-slider-thumb { -webkit-appearance: none; width: 12px; height: 12px; margin-top: -4px; border-radius: 50%; background: var(--accent); }
input[type="range"]::-moz-range-track { height: 4px; border-radius: 999px; background: var(--surface-3); }
input[type="range"]::-moz-range-thumb { width: 12px; height: 12px; border: 0; border-radius: 50%; background: var(--accent); }
section { min-width: 0; }
.sync-row { display: flex; align-items: center; flex-wrap: nowrap; gap: 8px; padding: 4px 0; font-size: var(--fs-xs); }
.sync-row input { flex: 1; min-width: 0; }
.sync-label { display: inline-flex; align-items: center; min-width: 72px; flex-shrink: 0; white-space: nowrap; color: var(--text-dim); }
.sync-label .tip { margin-left: 4px; }
.sync-error { padding: 5px 0; color: var(--danger); font-size: var(--fs-xxs); word-break: break-all; }
/* 限流提示用警示色而非错误色：这是外部服务的临时状态，不需要用户处理。 */
.sync-limit {
  display: flex; align-items: flex-start; gap: 6px;
  padding: 7px 9px; margin: 4px 0 2px;
  border: 1px solid rgba(245, 181, 68, .4); border-radius: var(--radius-sm);
  background: var(--warn-soft); color: var(--warn);
  font-size: var(--fs-xxs); line-height: 1.6;
}
.sync-limit .grow { flex: 1; min-width: 0; }
.sync-actions { display: flex; gap: 8px; padding-top: 8px; }
.login-box {
  margin-top: 10px; padding: 10px 12px; border: 1px dashed var(--accent);
  border-radius: var(--radius-sm); background: var(--accent-soft);
}
.login-box__code { font-size: 20px; font-weight: 700; letter-spacing: .12em; text-align: center; margin-bottom: 8px; }
.login-box__actions { display: flex; flex-wrap: nowrap; gap: 8px; justify-content: center; }
</style>
