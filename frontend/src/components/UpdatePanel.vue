<script setup lang="ts">
import { computed } from "vue";
import { useUpdate } from "@/stores/update";
import Icon from "./ui/Icon.vue";

/**
 * 更新进度面板：只在「关于 / 设置 → 更新」分组内渲染，主窗口不再有全局
 * 进度条。两处弹窗共用同一份状态，因此关闭后重新打开能接着看进度。
 */
const update = useUpdate();

const percentText = computed(() => `${Math.round(update.percent)}%`);

const sizeText = computed(() => {
  const { written = 0, total = 0, rate = 0 } = update.status;
  const parts: string[] = [];
  if (total > 0) parts.push(`${formatBytes(written)} / ${formatBytes(total)}`);
  else if (written > 0) parts.push(formatBytes(written));
  if (rate > 0 && update.downloading) parts.push(`${formatBytes(rate)}/s`);
  return parts.join(" · ");
});

function formatBytes(n: number): string {
  if (!Number.isFinite(n) || n <= 0) return "0 B";
  const units = ["B", "KB", "MB", "GB"];
  let value = n;
  let i = 0;
  while (value >= 1024 && i < units.length - 1) {
    value /= 1024;
    i += 1;
  }
  return `${value >= 100 || i === 0 ? Math.round(value) : value.toFixed(1)} ${units[i]}`;
}

const title = computed(() => {
  const s = update.status;
  switch (s.phase) {
    case "checking":
      return "正在检查新版本";
    case "available":
      return s.version ? `发现新版本 ${s.version}` : "发现新版本";
    case "downloading":
      return s.version ? `正在下载 ${s.version}` : "正在下载安装包";
    case "verifying":
      return "正在校验安装包";
    case "installing":
      return "正在安装更新";
    case "restarting":
      return "更新已就绪，应用即将重启";
    case "up-to-date":
      return "已是最新版本";
    case "error":
      return "更新失败";
    default:
      return "";
  }
});

const detail = computed(() => {
  const s = update.status;
  switch (s.phase) {
    case "checking":
      return "正在从 GitHub Release 获取版本信息…";
    case "available":
      return s.notes ? firstLine(s.notes) : "点击「立即更新」开始下载，完成后自动替换程序并重启。";
    case "downloading":
      return [percentText.value, sizeText.value].filter(Boolean).join(" · ");
    case "verifying":
      return "正在核对文件摘要与发布签名…";
    case "installing":
      return "正在解包并准备替换可执行文件…";
    case "restarting":
      return "程序将自动退出并重新启动到新版本，无需手动操作。";
    case "up-to-date":
      return s.current ? `当前版本 ${s.current} 已是最新。` : "当前版本已是最新。";
    case "error":
      return s.error || "请稍后重试，或手动到 GitHub Releases 下载。";
    default:
      return "";
  }
});

function firstLine(text: string): string {
  const line = text.split(/\r?\n/).find((l) => l.trim().length > 0) || "";
  return line.replace(/^#+\s*/, "").slice(0, 160);
}

const tone = computed(() => {
  switch (update.status.phase) {
    case "up-to-date":
      return "ok";
    case "error":
      return "danger";
    case "available":
      return "accent";
    default:
      return "busy";
  }
});

/** 只有真正在跑的阶段才显示不确定进度条（下载有自己的百分比）。 */
const indeterminate = computed(() =>
  ["checking", "verifying", "installing", "restarting"].includes(update.status.phase),
);
const showBar = computed(() => update.downloading || indeterminate.value);
</script>

<template>
  <div v-if="update.visible" class="update-panel" :class="`tone-${tone}`">
    <div class="up-icon">
      <Icon
        :name="update.status.phase === 'error' ? 'alert' : update.status.phase === 'up-to-date' ? 'check' : 'download'"
        :size="16"
      />
    </div>

    <div class="up-body">
      <div class="up-head">
        <strong class="up-title">{{ title }}</strong>
        <span v-if="update.status.current && update.status.phase !== 'up-to-date'" class="up-version mono">
          {{ update.status.current }}
        </span>
      </div>
      <p class="up-detail" :class="{ 'up-detail--error': update.status.phase === 'error' }">{{ detail }}</p>

      <div v-if="showBar" class="up-bar" :class="{ 'up-bar--indeterminate': indeterminate }">
        <span class="up-bar__fill" :style="indeterminate ? undefined : { width: `${update.percent}%` }"></span>
      </div>
    </div>

    <div class="up-actions">
      <button
        v-if="update.status.phase === 'available'"
        class="btn btn-primary btn-sm"
        @click="update.start()"
      >
        <Icon name="download" :size="12" /> 立即更新
      </button>
      <button
        v-else-if="update.status.phase === 'error'"
        class="btn btn-sm"
        @click="update.start()"
      >
        <Icon name="refresh" :size="12" /> 重试
      </button>
      <button
        v-if="!update.busy"
        class="btn btn-icon"
        title="收起"
        @click="update.dismiss()"
      >
        <Icon name="close" :size="12" />
      </button>
      <span v-else class="up-hint">可关闭本页，下载会继续</span>
    </div>
  </div>
</template>

<style scoped>
.update-panel {
  display: flex; align-items: flex-start; gap: 10px;
  padding: 10px 12px;
  border: 1px solid var(--border); border-radius: var(--radius);
  background: var(--surface-2); color: var(--text);
}

.up-icon {
  display: inline-flex; align-items: center; justify-content: center;
  width: 26px; height: 26px; flex-shrink: 0; border-radius: 8px;
  background: var(--surface-3); color: var(--text-dim);
}
.tone-accent .up-icon { background: var(--accent-soft); color: var(--accent-hover); }
.tone-ok .up-icon { background: var(--ok-soft); color: var(--ok); }
.tone-danger .up-icon { background: var(--danger-soft); color: var(--danger); }
.tone-busy .up-icon { background: var(--accent-soft); color: var(--accent-hover); }

.up-body { flex: 1; min-width: 0; display: flex; flex-direction: column; gap: 3px; }
.up-head { display: flex; align-items: baseline; gap: 8px; min-width: 0; }
.up-title { font-size: var(--fs-xs); font-weight: 600; }
.up-version { font-size: var(--fs-xxs); color: var(--text-faint); }
.up-detail {
  margin: 0; font-size: var(--fs-xxs); color: var(--text-dim);
  line-height: 1.5; overflow-wrap: anywhere;
}
.up-detail--error { color: var(--danger); }

.up-bar {
  position: relative; height: 4px; margin-top: 3px; border-radius: 999px;
  background: var(--surface-3); overflow: hidden;
}
.up-bar__fill {
  display: block; height: 100%; width: 0; border-radius: 999px;
  background: var(--accent); transition: width .18s ease;
}
.tone-ok .up-bar__fill { background: var(--ok); }
.up-bar--indeterminate .up-bar__fill {
  width: 34%; animation: up-slide 1.1s ease-in-out infinite;
}
@keyframes up-slide {
  0% { transform: translateX(-100%); }
  100% { transform: translateX(320%); }
}

.up-actions { display: flex; align-items: center; gap: 6px; flex-shrink: 0; }
.up-hint { font-size: var(--fs-xxs); color: var(--text-faint); white-space: nowrap; }
</style>
