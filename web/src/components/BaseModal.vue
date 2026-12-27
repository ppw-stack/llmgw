<script setup lang="ts">
import { onBeforeUnmount, onMounted, onUnmounted, ref } from 'vue';
import AppIcon from './AppIcon.vue';

withDefaults(
  defineProps<{
    title: string;
    wide?: boolean;
    /** full 让面板占满整个视口，用于承载嵌入的整页内容。 */
    full?: boolean;
    /** fullscreen 在标题栏提供浏览器原生全屏开关。 */
    fullscreen?: boolean;
  }>(),
  { wide: false, full: false, fullscreen: false },
);

const emit = defineEmits<{ close: [] }>();

const panel = ref<HTMLElement | null>(null);
const isFullscreen = ref(false);
const fullscreenError = ref('');

const FIELD_SELECTOR = 'input, textarea, select, [contenteditable]';

/** 记录字段的基线值，用于判断 Esc 时是否存在未保存的改动。 */
const baselineValues = new Map<Element, string>();

function fieldValue(field: Element): string {
  if (field instanceof HTMLInputElement) {
    return field.type === 'checkbox' || field.type === 'radio'
      ? String(field.checked)
      : field.value;
  }
  if (field instanceof HTMLTextAreaElement || field instanceof HTMLSelectElement) {
    return field.value;
  }
  return field.textContent;
}

/** 动态新增的字段在首次获得焦点时记录基线，避免把默认值误判为改动。 */
function onFocusIn(event: FocusEvent) {
  const target = event.target;
  if (!(target instanceof Element)) {
    return;
  }
  const field = target.closest(FIELD_SELECTOR);
  if (field && !baselineValues.has(field)) {
    baselineValues.set(field, fieldValue(field));
  }
}

function hasUnsavedChanges(): boolean {
  for (const [field, baseline] of baselineValues) {
    if (!panel.value?.contains(field)) {
      continue;
    }
    if (fieldValue(field) !== baseline) {
      return true;
    }
  }
  return false;
}

/** 全屏可能来自面板本身，也可能来自嵌入页面里的 iframe。 */
function hasFullscreenWithinPanel(): boolean {
  const fullscreenElement = document.fullscreenElement;
  return Boolean(fullscreenElement && panel.value?.contains(fullscreenElement));
}

function onFullscreenChange() {
  isFullscreen.value = document.fullscreenElement === panel.value;
  if (isFullscreen.value) {
    fullscreenError.value = '';
  }
}

/** 浏览器拒绝全屏请求时保留弹窗，并在标题栏说明原因。 */
async function toggleFullscreen() {
  fullscreenError.value = '';
  try {
    if (hasFullscreenWithinPanel()) {
      await document.exitFullscreen();
    } else if (panel.value) {
      await panel.value.requestFullscreen();
    }
  } catch {
    fullscreenError.value = '当前浏览器无法切换全屏，请检查浏览器权限';
  }
}

function onKeydown(event: KeyboardEvent) {
  if (event.key !== 'Escape' || event.defaultPrevented) {
    return;
  }
  // 原生全屏下的第一次 Esc 只退出全屏，不直接关闭弹窗。
  if (hasFullscreenWithinPanel()) {
    event.preventDefault();
    void toggleFullscreen();
    return;
  }
  // 仅在存在未保存改动时不关闭；焦点在面板、按钮或未改动的字段时都允许 Esc 关闭。
  if (hasUnsavedChanges()) {
    return;
  }
  emit('close');
}

onMounted(() => {
  panel.value?.querySelectorAll(FIELD_SELECTOR).forEach((field) => {
    baselineValues.set(field, fieldValue(field));
  });
  // 让面板获得初始焦点，Esc 才能在任何场景下都到达全局监听器。
  panel.value?.focus();
  window.addEventListener('keydown', onKeydown);
  document.addEventListener('fullscreenchange', onFullscreenChange);
});

onBeforeUnmount(() => {
  // 模板 ref 在 onUnmounted 时已置空，必须在此之前判断面板内是否有全屏元素；
  // 否则退出全屏分支是死代码，用户会停在无内容的原生全屏里。
  if (hasFullscreenWithinPanel()) {
    // 关闭弹窗时同步退出原生全屏；文档销毁后浏览器也会完成清理。
    void document.exitFullscreen().catch(() => undefined);
  }
});

onUnmounted(() => {
  window.removeEventListener('keydown', onKeydown);
  document.removeEventListener('fullscreenchange', onFullscreenChange);
});
</script>

<template>
  <div class="modal-backdrop" :class="{ full }" role="presentation" @click.self="emit('close')">
    <div
      ref="panel"
      class="modal-panel"
      :class="{ wide, full }"
      role="dialog"
      aria-modal="true"
      :aria-label="title"
      tabindex="-1"
      @focusin="onFocusIn"
    >
      <div class="modal-header">
        <h3>{{ title }}</h3>
        <div class="modal-actions">
          <span v-if="fullscreenError" class="modal-fullscreen-error" role="alert">
            {{ fullscreenError }}
          </span>
          <button
            v-if="fullscreen"
            type="button"
            class="icon-btn"
            :aria-label="isFullscreen ? '退出全屏' : '全屏展示'"
            :title="isFullscreen ? '退出全屏' : '全屏展示'"
            @click="toggleFullscreen"
          >
            <AppIcon :name="isFullscreen ? 'minimize' : 'maximize'" :size="16" />
          </button>
          <button type="button" class="icon-btn" aria-label="关闭弹窗" @click="emit('close')">
            <AppIcon name="close" :size="16" />
          </button>
        </div>
      </div>
      <div class="modal-body">
        <slot />
      </div>
      <div v-if="$slots.footer" class="modal-footer">
        <slot name="footer" />
      </div>
    </div>
  </div>
</template>

<style scoped>
.modal-backdrop {
  position: fixed;
  inset: 0;
  background: var(--backdrop);
  backdrop-filter: blur(2px);
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 20px;
  z-index: 60;
}

.modal-backdrop.full {
  padding: 0;
}

.modal-panel {
  width: 100%;
  max-width: 440px;
  max-height: 90vh;
  background: var(--bg-surface);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-xl);
  box-shadow: var(--shadow-lg);
  display: flex;
  flex-direction: column;
  overflow: hidden;
}

.modal-panel.wide {
  max-width: 780px;
}

/* 承载整页内容（如嵌入的管理页面）：占满整个页面，正文撑满剩余高度且不留内边距。 */
.modal-panel.full {
  width: 100%;
  max-width: none;
  height: 100vh;
  max-height: none;
  border: 0;
  border-radius: 0;
  box-shadow: none;
}

/* 支持 dvh 的引擎用动态视口高度，移动端工具栏收起时也不留空白；
   vh 作为兜底保留在独立规则里，避免被压缩器当作重复声明删除。 */
@supports (height: 100dvh) {
  .modal-panel.full {
    height: 100dvh;
  }
}

.modal-panel.full .modal-header {
  padding: 12px 16px;
}

.modal-panel.full .modal-body {
  flex: 1;
  min-height: 0;
  padding: 0;
  gap: 0;
  overflow: hidden;
}

.modal-panel.full .modal-footer {
  padding: 10px 16px;
}

/* 面板本身只承载初始焦点，默认不画焦点框，但键盘操作时保留可见提示。 */
.modal-panel:focus {
  outline: none;
}

.modal-panel:focus-visible {
  outline: 2px solid var(--accent);
  outline-offset: -2px;
}

.modal-header {
  flex-shrink: 0;
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  padding: 16px 20px;
  border-bottom: 1px solid var(--border-subtle);
}

.modal-actions {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-shrink: 0;
}

.modal-fullscreen-error {
  color: var(--danger);
  font-size: 12px;
}

.modal-body {
  padding: 20px;
  overflow-y: auto;
  display: flex;
  flex-direction: column;
  gap: 16px;
}

.modal-footer {
  flex-shrink: 0;
  padding: 14px 20px;
  border-top: 1px solid var(--border-subtle);
  background: var(--bg-elevated);
  display: flex;
  flex-direction: column;
  gap: 10px;
}
</style>
