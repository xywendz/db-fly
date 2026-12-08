<script setup lang="ts">
import { computed, ref, watch } from "vue";
import type { MenuItem } from "@/types/ui";
import Icon from "./Icon.vue";

const props = withDefaults(defineProps<{ open: boolean; x: number; y: number; items: MenuItem[] }>(), {
  x: 0,
  y: 0,
});
const emit = defineEmits<{ (e: "close"): void }>();

// 当前展开的二级菜单下标：由悬停驱动，避免点击展开后菜单互相遮挡。
const openSub = ref(-1);
watch(
  () => props.open,
  (open) => {
    if (!open) openSub.value = -1;
  },
);

// 防止菜单超出窗口边界。
const pos = computed(() => {
  const w = 190;
  const h = Math.min(props.items.length * 32 + 12, 420);
  return {
    left: Math.max(4, Math.min(props.x, window.innerWidth - w - 8)) + "px",
    top: Math.max(4, Math.min(props.y, window.innerHeight - h - 8)) + "px",
  };
});

// 右侧空间不足时子菜单向左展开，避免被窗口裁掉。
const subFlip = computed(() => props.x + 190 + 184 > window.innerWidth);

function pick(item: MenuItem) {
  if (item.disabled || item.separator || item.children?.length) return;
  emit("close");
  item.action?.();
}

function pickSub(item: MenuItem) {
  if (item.disabled || item.separator) return;
  emit("close");
  item.action?.();
}
</script>

<template>
  <Teleport to="body">
    <template v-if="open">
      <div class="ctx-overlay" @click="emit('close')" @contextmenu.prevent="emit('close')"></div>
      <div class="ctx-menu" :style="pos">
        <template v-for="(item, i) in items" :key="i">
          <div v-if="item.separator" class="ctx-sep"></div>
          <div v-else class="ctx-wrap" @mouseenter="openSub = item.children?.length ? i : -1">
            <button
              class="ctx-item"
              :class="{ danger: item.danger, 'has-sub': !!item.children?.length }"
              :disabled="item.disabled"
              @click="pick(item)"
            >
              <Icon v-if="item.icon" :name="item.icon" :size="14" />
              <span v-else style="width: 14px"></span>
              <span class="grow">{{ item.label }}</span>
              <Icon v-if="item.children?.length" name="chevron-right" :size="12" />
            </button>
            <div
              v-if="item.children?.length && openSub === i"
              class="ctx-menu ctx-sub"
              :class="{ 'sub-left': subFlip }"
            >
              <template v-for="(sub, j) in item.children" :key="j">
                <div v-if="sub.separator" class="ctx-sep"></div>
                <button
                  v-else
                  class="ctx-item"
                  :class="{ danger: sub.danger }"
                  :disabled="sub.disabled"
                  @click.stop="pickSub(sub)"
                >
                  <Icon v-if="sub.icon" :name="sub.icon" :size="14" />
                  <span v-else style="width: 14px"></span>
                  <span class="grow">{{ sub.label }}</span>
                </button>
              </template>
            </div>
          </div>
        </template>
      </div>
    </template>
  </Teleport>
</template>

<style scoped>
.ctx-overlay { position: fixed; inset: 0; z-index: 149; }
/* 二级菜单：定位相对于父级菜单项，悬停展开。
   根菜单不加滚动（滚动容器会裁掉子菜单），仅子菜单自身限高滚动。 */
.ctx-wrap { position: relative; }
.ctx-menu.ctx-sub {
  position: absolute; left: 100%; top: -5px; z-index: 151;
  max-height: min(60vh, 420px); overflow-y: auto;
}
.ctx-menu.ctx-sub.sub-left { left: auto; right: 100%; }
.ctx-item.has-sub .grow { color: var(--text); }
</style>
