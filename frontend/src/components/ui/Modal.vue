<script setup lang="ts">
import { onMounted, onUnmounted } from "vue";
import Icon from "./Icon.vue";

const props = withDefaults(
  defineProps<{
    open: boolean;
    title: string;
    subtitle?: string;
    width?: string;
    /** 需要固定高度的弹窗可传入，内容超出时由内部滚动区处理，避免切换页签时弹窗伸缩。 */
    height?: string;
    /** 追加到内容区的类名，供设置页等分栏布局去掉默认内边距与滚动。 */
    bodyClass?: string;
    /** 表单类弹窗可关闭遮罩关闭，避免误点弹窗外丢失已填内容。 */
    closeOnMask?: boolean;
    closeOnEsc?: boolean;
  }>(),
  { width: "480px", height: "", bodyClass: "", closeOnMask: true, closeOnEsc: true },
);
const emit = defineEmits<{ (e: "close"): void }>();

function onMaskClick() {
  if (props.closeOnMask) emit("close");
}
function onKey(e: KeyboardEvent) {
  if (e.key === "Escape" && props.open && props.closeOnEsc) {
    e.stopPropagation();
    emit("close");
  }
}
onMounted(() => window.addEventListener("keydown", onKey));
onUnmounted(() => window.removeEventListener("keydown", onKey));
</script>

<template>
  <Teleport to="body">
    <div v-if="open" class="modal-mask" @click.self="onMaskClick">
      <div class="modal" :style="{ width, ...(height ? { height } : {}) }" role="dialog" aria-modal="true">
        <div class="modal-head">
          <div class="grow">
            <h3>{{ title }}</h3>
            <p v-if="subtitle">{{ subtitle }}</p>
          </div>
          <button class="btn-icon" :title="closeOnEsc ? '关闭 (Esc)' : '关闭'" @click="emit('close')">
            <Icon name="close" />
          </button>
        </div>
        <div class="modal-body scroll" :class="bodyClass">
          <slot />
        </div>
        <div v-if="$slots.footer" class="modal-foot">
          <slot name="footer" />
        </div>
      </div>
    </div>
  </Teleport>
</template>
