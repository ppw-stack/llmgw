<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref } from 'vue';
import { api, formatTime } from '../api';
import AppIcon from '../components/AppIcon.vue';
import type {
  Instance,
  MagpieAccount,
  MagpieQuotaReport,
  MagpieQuotaReports,
  MagpieWindow,
} from '../types';
import { errorMessage } from '../utils/error';

/** 额度轮询间隔与倒计时刷新间隔。 */
const POLL_MS = 60_000;
const TICK_MS = 30_000;
/** 自定义 magpie 接入点的选择只保存在本机，不落库。 */
const SOURCE_KEY = 'llmgw.magpieSource';

function loadSource(): string {
  try {
    return window.localStorage.getItem(SOURCE_KEY) ?? '';
  } catch {
    return '';
  }
}

const reports = ref<MagpieQuotaReport[]>([]);
const instances = ref<Instance[]>([]);
const loading = ref(true);
const refreshing = ref(false);
const error = ref('');
const source = ref(loadSource());
const now = ref(Date.now());

let pollTimer: number | undefined;
let tickTimer: number | undefined;

/** 额度来源下拉：magpie 预设排在前面，其余接入点作为备选。 */
const sourceOptions = computed<Instance[]>(() =>
  [...instances.value].sort((a, b) => {
    const aMagpie = a.preset === 'magpie' ? 0 : 1;
    const bMagpie = b.preset === 'magpie' ? 0 : 1;
    if (aMagpie !== bMagpie) {
      return aMagpie - bMagpie;
    }
    return a.name.localeCompare(b.name);
  }),
);

const totalAccounts = computed<number>(() =>
  reports.value.reduce((sum, report) => sum + report.accounts.length, 0),
);

const riskyAccounts = computed<number>(() =>
  reports.value.reduce(
    (sum, report) => sum + report.accounts.filter((account) => accountRisk(account)).length,
    0,
  ),
);

function saveSource(value: string) {
  try {
    if (value) {
      window.localStorage.setItem(SOURCE_KEY, value);
    } else {
      window.localStorage.removeItem(SOURCE_KEY);
    }
  } catch {
    /* localStorage 不可用时只影响本机记忆 */
  }
}

function instanceLabel(inst: Instance): string {
  const kind = inst.preset_name ?? (inst.preset ? inst.preset : '自定义');
  return `${inst.name} · ${kind}`;
}

async function loadInstances() {
  try {
    instances.value = await api<Instance[]>('/instances');
  } catch {
    instances.value = [];
  }
}

/** 拉取 magpie 额度；refresh 为 true 时绕过服务端 60 秒缓存。 */
async function load(refresh = false) {
  error.value = '';
  try {
    const params = new URLSearchParams();
    if (source.value) {
      params.set('instance', source.value);
    }
    if (refresh) {
      params.set('refresh', '1');
    }
    const suffix = params.toString();
    const res = await api<MagpieQuotaReports>(`/magpie/quotas${suffix ? `?${suffix}` : ''}`);
    reports.value = res.reports ?? [];
  } catch (e) {
    error.value = errorMessage(e);
  } finally {
    loading.value = false;
  }
}

async function refresh() {
  refreshing.value = true;
  try {
    await load(true);
  } finally {
    refreshing.value = false;
  }
}

function onSourceChange() {
  saveSource(source.value);
  loading.value = true;
  void load(true);
}

/** 页面重新可见时立刻刷新一次。 */
function onVisibilityChange() {
  if (document.visibilityState === 'visible') {
    void load();
  }
}

function clampPercent(value: number): number {
  return Math.min(Math.max(value, 0), 100);
}

/** 窗口的已用百分比；纯文本、余额型窗口没有百分比。 */
function windowPercent(w: MagpieWindow): number | null {
  if (w.text) {
    return null;
  }
  if (typeof w.used === 'number' && Number.isFinite(w.used)) {
    return clampPercent(w.used);
  }
  if (typeof w.amount === 'number' && typeof w.limit === 'number' && w.limit > 0) {
    return clampPercent((w.amount / w.limit) * 100);
  }
  if (typeof w.remaining === 'number' && Number.isFinite(w.remaining)) {
    return clampPercent(100 - w.remaining);
  }
  return null;
}

function progressWidth(percent: number): string {
  return `${clampPercent(percent)}%`;
}

function progressLevel(percent: number): string {
  if (percent >= 90) {
    return 'danger';
  }
  if (percent >= 70) {
    return 'warn';
  }
  return 'ok';
}

function formatCompact(value: number): string {
  return new Intl.NumberFormat('zh-CN', { maximumFractionDigits: 2 }).format(value);
}

function formatCost(value: number): string {
  return new Intl.NumberFormat('zh-CN', {
    minimumFractionDigits: 2,
    maximumFractionDigits: 4,
  }).format(value);
}

/** 窗口的展示值：优先用 magpie 给的 display，其次用 amount/limit 或余额。 */
function windowText(w: MagpieWindow): string {
  if (w.display) {
    return w.display;
  }
  if (typeof w.amount === 'number' || typeof w.limit === 'number') {
    const amount = typeof w.amount === 'number' ? formatCompact(w.amount) : '-';
    const limit = typeof w.limit === 'number' ? formatCompact(w.limit) : '-';
    return `${amount} / ${limit}${w.unit ? ` ${w.unit}` : ''}`;
  }
  if (typeof w.remaining === 'number') {
    return `剩余 ${formatCompact(w.remaining)}%`;
  }
  return '—';
}

/** 窗口重置倒计时；没有重置时间时返回空字符串。 */
function resetText(resetsAt?: string): string {
  if (!resetsAt) {
    return '';
  }
  const target = new Date(resetsAt).getTime();
  if (Number.isNaN(target)) {
    return '';
  }
  const diff = target - now.value;
  if (diff <= 0) {
    return '即将重置';
  }
  const minutes = Math.floor(diff / 60_000);
  const days = Math.floor(minutes / 1440);
  const hours = Math.floor((minutes % 1440) / 60);
  if (days > 0) {
    return `${days} 天 ${hours} 小时后重置`;
  }
  if (hours > 0) {
    return `${hours} 小时 ${minutes % 60} 分后重置`;
  }
  if (minutes < 1) {
    return '不到 1 分钟后重置';
  }
  return `${minutes} 分钟后重置`;
}

/** magpie 自己的调用统计：只展示有数据的部分。 */
function holdsLine(w: MagpieWindow): string {
  const holds = w.holds;
  if (!holds) {
    return '';
  }
  const parts: string[] = [];
  const calls = holds.routed?.calls;
  if (typeof calls === 'number') {
    parts.push(`${formatCompact(calls)} 次调用`);
  }
  const tokens = holds.routed?.tokens ?? holds.tokens;
  if (typeof tokens === 'number') {
    parts.push(`${formatCompact(tokens)} tokens`);
  }
  const cost = holds.routed?.cost ?? holds.cost;
  if (typeof cost === 'number') {
    parts.push(`成本 ${formatCost(cost)}`);
  }
  return parts.length ? `magpie 统计：${parts.join(' · ')}` : '';
}

function accountRisk(account: MagpieAccount): boolean {
  return account.windows.some((w) => {
    const percent = windowPercent(w);
    return percent !== null && percent >= 90;
  });
}

function accountKey(account: MagpieAccount, index: number): string {
  return `${account.provider}:${account.user ?? ''}:${account.name}:${index}`;
}

onMounted(async () => {
  await Promise.all([loadInstances(), load()]);
  pollTimer = window.setInterval(() => {
    // 页面在后台时不打扰 magpie。
    if (document.visibilityState === 'visible') {
      void load();
    }
  }, POLL_MS);
  tickTimer = window.setInterval(() => {
    now.value = Date.now();
  }, TICK_MS);
  document.addEventListener('visibilitychange', onVisibilityChange);
});

onUnmounted(() => {
  if (pollTimer !== undefined) {
    window.clearInterval(pollTimer);
  }
  if (tickTimer !== undefined) {
    window.clearInterval(tickTimer);
  }
  document.removeEventListener('visibilitychange', onVisibilityChange);
});
</script>

<template>
  <section class="page">
    <div class="page-head">
      <div class="page-title-group">
        <h2>Magpie 额度</h2>
        <p class="page-desc">
          读取 magpie 网关的 /v1/magpie/quotas，展示每个账号的套餐、积分与额度窗口。
        </p>
      </div>
      <div class="row">
        <div class="magpie-source">
          <label for="magpie-source">额度来源</label>
          <select id="magpie-source" v-model="source" @change="onSourceChange">
            <option value="">自动（magpie 预设接入点）</option>
            <option v-for="inst in sourceOptions" :key="inst.id" :value="String(inst.id)">
              {{ instanceLabel(inst) }}
            </option>
          </select>
        </div>
        <button type="button" class="ghost" :disabled="refreshing" @click="refresh">
          <AppIcon name="refresh" :size="14" />
          <span>{{ refreshing ? '刷新中…' : '刷新' }}</span>
        </button>
      </div>
    </div>

    <p v-if="error" class="error">{{ error }}</p>

    <div v-if="loading" class="card stack">
      <div class="skeleton-line" style="width: 36%" />
      <div class="skeleton-line" style="width: 72%" />
      <div class="skeleton-line" style="width: 54%" />
    </div>

    <div v-else-if="!reports.length" class="card empty-state">
      <span class="empty-icon"><AppIcon name="quota" :size="18" /></span>
      <p v-if="source">当前选择的接入点没有返回 magpie 额度。</p>
      <p v-else>还没有使用 magpie 预设的接入点。</p>
      <p class="small">
        在「上游接入点」创建 magpie 接入点，或在右上角「额度来源」里选择已有的自定义 magpie 网关。
      </p>
      <a class="btn primary sm" href="#instances">
        <AppIcon name="instances" :size="14" />
        <span>去配置接入点</span>
      </a>
    </div>

    <template v-else>
      <div class="row magpie-summary">
        <span class="badge">{{ reports.length }} 个网关</span>
        <span class="badge">{{ totalAccounts }} 个账号</span>
        <span class="badge" :class="{ danger: riskyAccounts > 0 }">
          {{ riskyAccounts }} 个账号接近用尽
        </span>
        <span class="muted small">每 60 秒自动刷新</span>
      </div>

      <div v-for="report in reports" :key="report.instance_id" class="card entity-card">
        <div class="entity-head">
          <div class="row">
            <h3>{{ report.instance }}</h3>
            <span class="badge">{{ report.accounts.length }} 个账号</span>
            <span v-if="report.preset" class="badge builtin">{{ report.preset }}</span>
          </div>
          <span v-if="report.fetched_at" class="muted small">
            读取于 {{ formatTime(report.fetched_at) }}
          </span>
        </div>

        <p v-if="report.error" class="alert warn">{{ report.error }}</p>
        <p v-else-if="!report.accounts.length" class="muted small">magpie 没有返回任何账号。</p>

        <div v-else class="magpie-accounts">
          <article
            v-for="(account, accountIndex) in report.accounts"
            :key="accountKey(account, accountIndex)"
            class="magpie-account"
          >
            <div class="magpie-account-head">
              <div class="row">
                <span class="badge accent">{{ account.provider }}</span>
                <strong>{{ account.name }}</strong>
                <span v-if="account.plan" class="badge">{{ account.plan }}</span>
                <span v-if="accountRisk(account)" class="badge danger">接近用尽</span>
              </div>
              <code v-if="account.user" class="small">{{ account.user }}</code>
            </div>

            <div class="magpie-account-meta">
              <span v-if="account.balance">余额 {{ account.balance }}</span>
              <span v-if="account.read_at">读取 {{ formatTime(account.read_at) }}</span>
              <span v-if="account.until">到期 {{ formatTime(account.until) }}</span>
              <span v-if="account.renew">续费 {{ account.renew }}</span>
            </div>

            <div class="magpie-windows">
              <div
                v-for="(w, windowIndex) in account.windows"
                :key="`${w.name}:${windowIndex}`"
                class="magpie-window"
              >
                <div class="magpie-window-line">
                  <span class="magpie-window-name">{{ w.name }}</span>
                  <template v-if="windowPercent(w) !== null">
                    <span class="quota-track">
                      <span
                        class="quota-fill"
                        :class="progressLevel(windowPercent(w) ?? 0)"
                        :style="{ width: progressWidth(windowPercent(w) ?? 0) }"
                      />
                    </span>
                    <span class="quota-value"> 已用 {{ Math.round(windowPercent(w) ?? 0) }}% </span>
                  </template>
                  <span v-else class="magpie-window-text">{{ windowText(w) }}</span>
                </div>
                <div class="magpie-window-meta">
                  <span v-if="windowPercent(w) !== null">{{ windowText(w) }}</span>
                  <span v-if="w.resets_at">
                    {{ resetText(w.resets_at) }} · {{ formatTime(w.resets_at) }}
                  </span>
                  <span v-if="w.runs_out_at"> 预计 {{ formatTime(w.runs_out_at) }} 用完 </span>
                  <span v-if="w.holds_why">状态 {{ w.holds_why }}</span>
                </div>
                <div v-if="holdsLine(w)" class="magpie-window-holds">
                  {{ holdsLine(w) }}
                </div>
              </div>
            </div>
          </article>
        </div>
      </div>
    </template>
  </section>
</template>

<style scoped>
.magpie-source {
  display: flex;
  align-items: center;
  gap: 8px;
}

.magpie-source label {
  color: var(--text-secondary);
  font-size: 12.5px;
  white-space: nowrap;
}

.magpie-source select {
  min-width: 220px;
}

.magpie-summary {
  flex-wrap: wrap;
}

.magpie-accounts {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.magpie-account {
  display: flex;
  flex-direction: column;
  gap: 10px;
  padding: 12px 14px;
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-md);
  background: var(--bg-elevated);
}

.magpie-account-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  flex-wrap: wrap;
}

.magpie-account-meta {
  display: flex;
  flex-wrap: wrap;
  gap: 4px 16px;
  color: var(--text-secondary);
  font-size: 12.5px;
}

.magpie-windows {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.magpie-window {
  display: flex;
  flex-direction: column;
  gap: 4px;
}

.magpie-window-line {
  display: grid;
  grid-template-columns: minmax(110px, 160px) 1fr auto;
  align-items: center;
  gap: 12px;
  font-size: 13px;
}

.magpie-window-name {
  color: var(--text-primary);
  font-weight: 500;
}

.magpie-window-text {
  color: var(--text-primary);
  font-variant-numeric: tabular-nums;
}

.magpie-window-meta {
  display: flex;
  flex-wrap: wrap;
  gap: 4px 14px;
  color: var(--text-muted);
  font-size: 12px;
}

.magpie-window-holds {
  color: var(--text-muted);
  font-size: 12px;
}

@media (max-width: 640px) {
  .magpie-window-line {
    grid-template-columns: 1fr auto;
  }

  .quota-track {
    grid-column: 1 / -1;
    order: 3;
  }
}
</style>
