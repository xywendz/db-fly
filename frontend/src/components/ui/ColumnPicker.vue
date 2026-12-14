<script setup lang="ts">
// 索引列多选控件：点单元格展开候选列，勾选即加入，选中项以 chip 展示。
//
// 为什么不用 <select multiple>：原生多选要按住 Ctrl 点，且无法表达「第 1 列 / 第 2 列」
// 的顺序 —— 而复合索引的列顺序是有语义的。这里用 chip + 序号表达顺序。
// 菜单用 Teleport + fixed 定位：调用方通常在 overflow:auto 的表格容器里，
// 绝对定位的下拉会被容器裁掉。
import { computed, onBeforeUnmount, onMounted, ref } from "vue";
import Icon from "./Icon.vue";

const props = withDefaults(
  defineProps<{
    modelValue: string[];
    /** 候选列名（已去重、去空）。 */
    options: string[];
    placeholder?: string;
    disabled?: boolean;
  }>(),
  { placeholder: "选择列…", disabled: false },
);
const emit = defineEmits<{ (e: "update:modelValue", value: string[]): void }>();

const control = ref<HTMLElement | null>(null);
const menu = ref<HTMLElement | null>(null);
const open = ref(false);
const menuStyle = ref<Record<string, string>>({});

function place() {
  const rect = control.value?.getBoundingClientRect();
  if (!rect) return;
  const width = Math.max(rect.width, 208);
  const left = Math.max(6, Math.min(rect.left, window.innerWidth - width - 6));
  const below = window.innerHeight - rect.bottom - 8;
  const above = rect.top - 8;
  // 下方空间不足且上方更宽裕时向上展开，避免菜单被视口截断。
  const flip = below < 180 && above > below;
  const maxHeight = Math.min(280, Math.max(120, flip ? above : below));
  menuStyle.value = {
    left: `${left}px`,
    top: `${flip ? Math.max(6, rect.top - maxHeight - 4) : rect.bottom + 4}px`,
    width: `${width}px`,
    maxHeight: `${maxHeight}px`,
  };
}

function toggle() {
  if (props.disabled) return;
  if (open.value) {
    open.value = false;
    return;
  }
  place();
  open.value = true;
}
function close() {
  open.value = false;
}

function isSelected(col: string) {
  return props.modelValue.includes(col);
}
function pick(col: string) {
  emit(
    "update:modelValue",
    isSelected(col) ? props.modelValue.filter((c) => c !== col) : [...props.modelValue, col],
  );
}
function remove(col: string) {
  emit("update:modelValue", props.modelValue.filter((c) => c !== col));
}
function clearAll() {
  emit("update:modelValue", []);
}

function onDocDown(e: PointerEvent) {
  if (!open.value) return;
  const target = e.target as Node | null;
  if (control.value?.contains(target) || menu.value?.contains(target)) return;
  close();
}
function onKeydown(e: KeyboardEvent) {
  if (e.key === "Escape") close();
}
function onScroll(e: Event) {
  if (!open.value) return;
  // 菜单自身滚动不关闭；表格/页面滚动时关闭，避免菜单与控件脱位。
  if (menu.value?.contains(e.target as Node)) return;
  close();
}

onMounted(() => {
  window.addEventListener("pointerdown", onDocDown, true);
  window.addEventListener("keydown", onKeydown);
  window.addEventListener("scroll", onScroll, true);
  window.addEventListener("resize", close);
});
onBeforeUnmount(() => {
  window.removeEventListener("pointerdown", onDocDown, true);
  window.removeEventListener("keydown", onKeydown);
  window.removeEventListener("scroll", onScroll, true);
  window.removeEventListener("resize", close);
});

const summary = computed(() => props.modelValue.join(", "));
</script>

<template>
  <div ref="control" class="column-picker" :class="{ open, disabled: props.disabled }">
    <button
      type="button"
      class="cp-control"
      :disabled="props.disabled"
      :title="summary || props.placeholder"
      @click="toggle"
    >
      <template v-if="props.modelValue.length">
        <span v-for="col in props.modelValue" :key="col" class="cp-chip">
          <span class="cp-chip__text">{{ col }}</span>
          <span class="cp-chip__x" :title="`移除 ${col}`" @click.stop="remove(col)">
            <Icon name="close" :size="9" :stroke-width="2.6" />
          </span>
        </span>
      </template>
      <span v-else class="cp-placeholder">{{ props.placeholder }}</span>
      <Icon name="chevron-down" :size="12" class="cp-caret" />
    </button>

    <Teleport to="body">
      <div v-if="open" ref="menu" class="cp-menu" :style="menuStyle">
        <div class="cp-menu__head">
          <span>选择列</span>
          <span class="cp-menu__count">{{ props.modelValue.length }}/{{ props.options.length }}</span>
          <span class="grow"></span>
          <button v-if="props.modelValue.length" type="button" class="cp-clear" @click="clearAll">清空</button>
        </div>
        <button
          v-for="col in props.options"
          :key="col"
          type="button"
          class="cp-option"
          :class="{ active: isSelected(col) }"
          @click="pick(col)"
        >
          <span class="cp-box"><Icon v-if="isSelected(col)" name="check" :size="10" :stroke-width="3" /></span>
          <span class="truncate mono">{{ col }}</span>
          <span v-if="isSelected(col)" class="cp-order">{{ props.modelValue.indexOf(col) + 1 }}</span>
        </button>
        <div v-if="!props.options.length" class="cp-empty">还没有可用字段，请先定义列名</div>
      </div>
    </Teleport>
  </div>
</template>

<style scoped>
.column-picker { position: relative; width: 100%; min-width: 0; }

/* 控件本身不画边框：它铺满所在单元格，网格线由 td 提供。 */
.cp-control {
  display: flex; align-items: center; flex-wrap: wrap; gap: 4px;
  width: 100%; min-height: 28px; padding: 4px 8px;
  background: transparent; border: 0; border-radius: 0;
  color: var(--text); font-size: var(--fs-xs); font-family: inherit;
  text-align: left; cursor: pointer;
}
.cp-control:hover { background: var(--surface-2); }
.column-picker.open .cp-control {
  background: var(--surface-2);
  box-shadow: inset 0 0 0 2px var(--accent);
}
.column-picker.disabled .cp-control { cursor: not-allowed; color: var(--text-faint); }

.cp-placeholder { color: var(--text-faint); }
.cp-caret { margin-left: auto; color: var(--text-faint); flex-shrink: 0; }

.cp-chip {
  display: inline-flex; align-items: center; gap: 2px;
  max-width: 100%; padding: 1px 4px 1px 7px;
  border-radius: 999px; background: var(--accent-soft); color: var(--accent-hover);
  font-family: var(--mono); font-size: 10.5px; font-weight: 600; line-height: 16px;
}
.cp-chip__text { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.cp-chip__x {
  display: inline-flex; align-items: center; justify-content: center;
  width: 13px; height: 13px; border-radius: 50%; color: var(--accent-hover);
  opacity: .55; cursor: pointer;
}
.cp-chip__x:hover { opacity: 1; background: var(--accent-soft); }

.cp-menu {
  position: fixed; z-index: 900; overflow: auto; padding: 4px;
  background: var(--surface-3); border: 1px solid var(--border-strong);
  border-radius: var(--radius-sm); box-shadow: var(--shadow);
}
.cp-menu__head {
  display: flex; align-items: center; gap: 6px;
  padding: 3px 6px 5px; font-size: var(--fs-xxs); color: var(--text-faint);
  font-weight: 600; letter-spacing: .04em;
}
.cp-menu__count { font-variant-numeric: tabular-nums; font-weight: 500; }
.cp-clear {
  background: transparent; border: 0; padding: 0 2px;
  color: var(--text-faint); font-size: var(--fs-xxs); cursor: pointer;
}
.cp-clear:hover { color: var(--danger); }

.cp-option {
  display: flex; align-items: center; gap: 7px; width: 100%;
  padding: 5px 6px; border: 0; border-radius: 4px;
  background: transparent; color: var(--text);
  font-size: var(--fs-xs); text-align: left; cursor: pointer;
}
.cp-option:hover { background: var(--accent-soft); }
.cp-option.active { color: var(--accent-hover); }
.cp-box {
  display: inline-flex; align-items: center; justify-content: center;
  width: 13px; height: 13px; flex-shrink: 0;
  border: 1px solid var(--border-strong); border-radius: 3px;
  color: var(--accent-contrast);
}
.cp-option.active .cp-box { background: var(--accent); border-color: var(--accent); }
.cp-order {
  margin-left: auto; padding-left: 6px;
  font-size: 10px; font-weight: 700; color: var(--accent);
  font-variant-numeric: tabular-nums;
}
.cp-empty { padding: 8px 6px; font-size: var(--fs-xs); color: var(--text-faint); text-align: center; }
</style>
