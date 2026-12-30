<script setup lang="ts">
import { onMounted, onUnmounted, ref } from 'vue';
import AppIcon from './AppIcon.vue';

defineProps<{
  title: string;
  subtitle?: string;
  badges?: string[];
}>();

const emit = defineEmits<{ close: [] }>();

const panel = ref<HTMLElement | null>(null);

function onKeydown(event: KeyboardEvent) {
  if (event.key === 'Escape' && !event.defaultPrevented) {
    emit('close');
  }
}

onMounted(() => {
  panel.value?.focus();
  window.addEventListener('keydown', onKeydown);
});

onUnmounted(() => {
  window.removeEventListener('keydown', onKeydown);
});
</script>

<template>
  <div class="drawer-overlay" role="presentation" @click.self="emit('close')">
    <aside
      ref="panel"
      class="drawer-panel"
      role="dialog"
      aria-modal="true"
      :aria-label="title"
      tabindex="-1"
    >
      <header class="drawer-head">
        <div class="drawer-head-main">
          <div class="row" style="gap: 8px; flex-wrap: wrap">
            <h3>{{ title }}</h3>
            <span
              v-for="badge in badges ?? []"
              :key="badge"
              class="badge"
              :class="{ builtin: badge === '内置端点', accent: badge === '账号池' }"
            >
              {{ badge }}
            </span>
          </div>
          <p v-if="subtitle" class="small muted">{{ subtitle }}</p>
        </div>
        <button type="button" class="icon-btn" aria-label="关闭账号管理抽屉" @click="emit('close')">
          <AppIcon name="close" :size="16" />
        </button>
      </header>

      <div class="drawer-body">
        <slot />
      </div>

      <footer class="drawer-foot">
        <slot name="footer">
          <div class="row space-between" style="width: 100%">
            <span class="small muted">改动会立即生效并同步至路由账号池</span>
            <button type="button" class="ghost" @click="emit('close')">关闭</button>
          </div>
        </slot>
      </footer>
    </aside>
  </div>
</template>

<style scoped>
.drawer-overlay {
  position: fixed;
  inset: 0;
  background: var(--backdrop);
  backdrop-filter: blur(2px);
  display: flex;
  justify-content: flex-end;
  z-index: 55;
}

.drawer-panel {
  width: min(580px, 100vw);
  height: 100vh;
  background: var(--bg-surface);
  border-left: 1px solid var(--border-subtle);
  box-shadow: var(--shadow-lg);
  display: flex;
  flex-direction: column;
  overflow: hidden;
}

@supports (height: 100dvh) {
  .drawer-panel {
    height: 100dvh;
  }
}

.drawer-panel:focus {
  outline: none;
}

.drawer-panel:focus-visible {
  outline: 2px solid var(--accent);
  outline-offset: -2px;
}

.drawer-head {
  flex-shrink: 0;
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 12px;
  padding: 18px 22px;
  border-bottom: 1px solid var(--border-subtle);
  background: var(--bg-surface);
}

.drawer-head-main {
  display: flex;
  flex-direction: column;
  gap: 4px;
  min-width: 0;
}

.drawer-body {
  flex: 1;
  min-height: 0;
  overflow-y: auto;
  padding: 18px 22px;
  display: flex;
  flex-direction: column;
  gap: 14px;
}

.drawer-foot {
  flex-shrink: 0;
  padding: 12px 22px;
  border-top: 1px solid var(--border-subtle);
  background: var(--bg-elevated);
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
}
</style>
