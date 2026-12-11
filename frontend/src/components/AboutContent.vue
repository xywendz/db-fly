<script setup lang="ts">
import { runtimeMode } from "@/runtime";
import type { AppInfo } from "@/types/domain";
import { useUpdate } from "@/stores/update";
import Icon from "./ui/Icon.vue";
import UpdatePanel from "./UpdatePanel.vue";

// 关于弹窗与设置页的「关于 / 更新」分组共用这一份内容，避免两处展示漂移。
withDefaults(
  defineProps<{
    info: AppInfo | null;
    error?: string;
    showHero?: boolean;
    showInfo?: boolean;
    showUpdate?: boolean;
  }>(),
  { error: "", showHero: true, showInfo: true, showUpdate: false },
);

// 更新进度由后端推送，界面只渲染；这里不再有「已向更新器发起检查」这类
// 一次性提示——状态面板本身就是结果。
const update = useUpdate();
</script>

<template>
  <div class="about-content">
    <div v-if="showHero" class="about-hero">
      <img src="/logo.png" alt="db-fly" class="about-logo" />
      <div class="about-title">
        <h2>db-fly</h2>
        <p>模块化、多数据库、跨平台的数据库客户端</p>
        <span class="badge badge-accent">{{ runtimeMode === "web" ? "Web + Vue 3" : "wails3 + Vue 3" }}</span>
      </div>
    </div>

    <div v-if="showInfo" class="about-section">
      <div class="about-section-title">运行信息</div>
      <template v-if="info">
        <div class="about-info-row">
          <span class="about-label">当前版本</span>
          <span class="about-value mono">{{ info.version }}</span>
        </div>
        <div class="about-info-row">
          <span class="about-label">数据目录</span>
          <span class="about-value mono about-path" :title="info.data_dir">{{ info.data_dir }}</span>
        </div>
        <div class="about-info-row">
          <span class="about-label">凭证实现</span>
          <span class="about-value">{{ info.secrets_name }}</span>
        </div>
        <div class="about-info-row">
          <span class="about-label">已注册类型</span>
          <div class="about-kinds">
            <span v-for="k in info.kinds" :key="k" class="badge">{{ k }}</span>
          </div>
        </div>
      </template>
      <p v-else class="dim" style="font-size: 12px; margin: 0">{{ error || "正在读取运行信息…" }}</p>
      <div class="about-info-row">
        <span class="about-label">仓库地址</span>
        <span class="about-value">
          <a
            class="about-link mono"
            :href="info?.repository || 'https://github.com/xywendz/db-fly'"
            target="_blank"
            rel="noopener noreferrer"
          >{{ info?.repository || "https://github.com/xywendz/db-fly" }}</a>
        </span>
      </div>
    </div>

    <div v-if="showUpdate && runtimeMode === 'gui'" class="about-section about-update">
      <div class="about-update-title"><Icon name="download" :size="15" /> 软件更新</div>
      <div class="about-update-row">
        <span class="about-value mono">{{ info?.version || "—" }}</span>
        <button class="btn btn-primary" :disabled="update.busy" @click="update.start()">
          <Icon name="refresh" :size="13" /> {{ update.busy ? "更新中…" : "检查更新" }}
        </button>
      </div>
      <!-- 进度就地显示在按钮下方，不再弹出独立窗口；关闭本页不影响下载。 -->
      <UpdatePanel />
      <p v-if="!update.visible" class="about-update-status">
        检查 GitHub Release 上的新版本；下载完成后自动替换程序并重启。
      </p>
    </div>
  </div>
</template>

<style scoped>
.about-content { display: flex; flex-direction: column; gap: 14px; }
.about-hero { display: flex; align-items: center; gap: 14px; }
.about-logo { width: 56px; height: 56px; border-radius: 14px; box-shadow: var(--shadow); flex-shrink: 0; }
.about-title h2 { font-size: 17px; line-height: 1.2; }
.about-title p { font-size: var(--fs-xs); color: var(--text-dim); margin: 3px 0 7px; }
.about-section {
  display: flex; flex-direction: column; gap: 2px;
  padding: 10px 12px; border: 1px solid var(--border);
  border-radius: var(--radius); background: var(--surface-2);
}
.about-section-title { font-size: var(--fs-xs); font-weight: 600; color: var(--text-dim); margin-bottom: 6px; }
.about-info-row { display: flex; align-items: flex-start; gap: 10px; padding: 5px 0; }
.about-info-row + .about-info-row { border-top: 1px dashed var(--border); }
.about-label { width: 72px; flex-shrink: 0; font-size: var(--fs-xs); color: var(--text-dim); }
.about-value { flex: 1; min-width: 0; font-size: var(--fs-xs); word-break: break-all; }
.about-path { max-height: 32px; overflow: auto; }
.about-kinds { display: flex; flex-wrap: wrap; gap: 5px; flex: 1; min-width: 0; }
.about-link { color: var(--accent); text-decoration: none; word-break: break-all; }
.about-link:hover { text-decoration: underline; }
.about-update-title { display: flex; align-items: center; gap: 6px; font-size: var(--fs-xs); font-weight: 600; }
.about-update-row { display: flex; align-items: center; gap: 10px; padding: 6px 0; }
.about-update-status { margin: 4px 0 0; font-size: var(--fs-xxs); color: var(--text-faint); line-height: 1.5; }
</style>
