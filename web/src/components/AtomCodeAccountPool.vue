<script setup lang="ts">
import { onUnmounted, ref, watch } from 'vue';
import { api } from '../api';
import type { AtomCodeAccountView, AtomCodeAuthView } from '../types';
import { confirmAction } from '../utils/confirm';
import { errorMessage } from '../utils/error';

const props = defineProps<{
  instanceId: number;
  instanceName: string;
  auth?: AtomCodeAuthView | undefined;
}>();

const emit = defineEmits<{
  updated: [auth: AtomCodeAuthView];
}>();

const startingLogin = ref(false);
const cancellingLogin = ref(false);
const checking = ref(false);
const busyUid = ref('');
const editingProxyUid = ref('');
const editingProxyValue = ref('');
const errorText = ref('');
const noticeText = ref('');

let pollTimer: number | null = null;

function stopPoll(): void {
  if (pollTimer !== null) {
    window.clearTimeout(pollTimer);
    pollTimer = null;
  }
}

function schedulePoll(): void {
  stopPoll();
  pollTimer = window.setTimeout(() => {
    void pollAuth();
  }, 2500);
}

async function pollAuth(): Promise<void> {
  try {
    const view = await api<AtomCodeAuthView>(`/instances/${props.instanceId}/atomcode/auth`);
    emit('updated', view);
    if (view.status === 'pending') {
      schedulePoll();
    } else {
      stopPoll();
    }
  } catch {
    stopPoll();
  }
}

watch(
  () => props.auth?.status,
  (status) => {
    if (status === 'pending') {
      schedulePoll();
    } else {
      stopPoll();
    }
  },
  { immediate: true },
);

onUnmounted(() => {
  stopPoll();
});

async function startBrowserLogin(): Promise<void> {
  errorText.value = '';
  noticeText.value = '';
  startingLogin.value = true;
  try {
    const view = await api<AtomCodeAuthView>(`/instances/${props.instanceId}/atomcode/login`, {
      method: 'POST',
      body: JSON.stringify({}),
    });
    emit('updated', view);
    if (view.login_url) {
      window.open(view.login_url, '_blank', 'noopener,noreferrer');
      noticeText.value = '已打开 AtomGit 登录页面，授权完成后将自动加入账号池';
    } else {
      noticeText.value = '已发起 AtomGit 登录';
    }
    schedulePoll();
  } catch (err: unknown) {
    errorText.value = errorMessage(err);
  } finally {
    startingLogin.value = false;
  }
}

async function cancelLogin(): Promise<void> {
  cancellingLogin.value = true;
  errorText.value = '';
  try {
    const view = await api<AtomCodeAuthView>(
      `/instances/${props.instanceId}/atomcode/login/cancel`,
      { method: 'POST' },
    );
    stopPoll();
    emit('updated', view);
    noticeText.value = '已取消待完成的登录';
  } catch (err: unknown) {
    errorText.value = errorMessage(err);
  } finally {
    cancellingLogin.value = false;
  }
}

async function runCheckin(uid?: string): Promise<void> {
  errorText.value = '';
  noticeText.value = '';
  if (uid) {
    busyUid.value = uid;
  } else {
    checking.value = true;
  }
  try {
    const res = await api<{
      results: { uid: string; claimed: boolean; status: string; message?: string }[];
      auth: AtomCodeAuthView;
    }>(`/instances/${props.instanceId}/atomcode/checkin`, {
      method: 'POST',
      body: JSON.stringify(uid ? { uid } : {}),
    });
    emit('updated', res.auth);
    const okCount = res.results.filter((r) => r.claimed).length;
    noticeText.value = `领取/签到完成：成功 ${okCount} / ${res.results.length} 个账号`;
  } catch (err: unknown) {
    errorText.value = errorMessage(err);
  } finally {
    checking.value = false;
    busyUid.value = '';
  }
}

async function refreshAccount(uid: string): Promise<void> {
  errorText.value = '';
  noticeText.value = '';
  busyUid.value = uid;
  try {
    const view = await api<AtomCodeAuthView>(`/instances/${props.instanceId}/atomcode/refresh`, {
      method: 'POST',
      body: JSON.stringify({ uid }),
    });
    emit('updated', view);
    noticeText.value = '已刷新令牌与套餐状态';
  } catch (err: unknown) {
    errorText.value = errorMessage(err);
  } finally {
    busyUid.value = '';
  }
}

function startEditProxy(acct: AtomCodeAccountView): void {
  editingProxyUid.value = acct.uid;
  editingProxyValue.value = acct.proxy_url ?? '';
  errorText.value = '';
}

function cancelEditProxy(): void {
  editingProxyUid.value = '';
  editingProxyValue.value = '';
}

async function saveProxy(uid: string): Promise<void> {
  errorText.value = '';
  busyUid.value = uid;
  try {
    const view = await api<AtomCodeAuthView>(
      `/instances/${props.instanceId}/atomcode/accounts/proxy`,
      {
        method: 'POST',
        body: JSON.stringify({ uid, proxy_url: editingProxyValue.value.trim() }),
      },
    );
    emit('updated', view);
    cancelEditProxy();
    noticeText.value = '代理设置已更新';
  } catch (err: unknown) {
    errorText.value = errorMessage(err);
  } finally {
    busyUid.value = '';
  }
}

async function removeAccount(acct: AtomCodeAccountView): Promise<void> {
  const label = acct.email || acct.name || acct.uid;
  const ok = confirmAction(`确定要从「${props.instanceName}」移除账号 ${label} 吗？`);
  if (!ok) return;
  errorText.value = '';
  busyUid.value = acct.uid;
  try {
    const view = await api<AtomCodeAuthView>(
      `/instances/${props.instanceId}/atomcode/accounts/delete`,
      {
        method: 'POST',
        body: JSON.stringify({ uid: acct.uid }),
      },
    );
    emit('updated', view);
    noticeText.value = `已移除账号 ${label}`;
  } catch (err: unknown) {
    errorText.value = errorMessage(err);
  } finally {
    busyUid.value = '';
  }
}

function formatExpiry(unix?: number): string {
  if (!unix) return '';
  return new Date(unix * 1000).toLocaleString();
}
</script>

<template>
  <div class="pool-panel">
    <div class="pool-panel-head">
      <div class="row" style="gap: 8px; flex-wrap: wrap">
        <span class="pool-panel-title">AtomCode 账号池</span>
        <span class="badge" :class="auth?.status === 'ready' ? 'ok' : 'off'">
          {{
            auth?.status === 'pending'
              ? '等待授权'
              : auth?.status === 'ready'
                ? `${auth.accounts.length} 个账号`
                : auth?.status === 'expired'
                  ? '凭证已过期'
                  : '未登录'
          }}
        </span>
      </div>
      <div class="row" style="gap: 6px; flex-wrap: wrap">
        <button
          v-if="(auth?.accounts.length ?? 0) > 0"
          type="button"
          class="ghost sm"
          :disabled="checking"
          @click="runCheckin()"
        >
          {{ checking ? '领取中…' : '全部领取' }}
        </button>
        <button
          type="button"
          class="primary sm"
          :disabled="startingLogin"
          @click="startBrowserLogin"
        >
          {{ startingLogin ? '发起中…' : '添加账号（OAuth）' }}
        </button>
      </div>
    </div>

    <p v-if="errorText || auth?.error" class="small status-bad">
      {{ errorText || auth?.error }}
    </p>
    <p v-if="noticeText" class="small status-ok">{{ noticeText }}</p>

    <div v-if="auth?.status === 'pending'" class="pool-subcard">
      <div class="row space-between small" style="gap: 8px; flex-wrap: wrap">
        <span class="muted">
          请在浏览器完成 AtomGit 授权
          <a v-if="auth.login_url" :href="auth.login_url" target="_blank" rel="noopener noreferrer">
            重新打开登录页
          </a>
        </span>
        <button
          type="button"
          class="ghost danger sm"
          :disabled="cancellingLogin"
          @click="cancelLogin"
        >
          取消登录
        </button>
      </div>
    </div>

    <div v-if="(auth?.accounts.length ?? 0) === 0 && auth?.status !== 'pending'" class="field-hint">
      暂无已登录账号，请点击右上角「添加账号（OAuth）」完成 AtomGit 浏览器授权。
    </div>

    <div v-else-if="(auth?.accounts.length ?? 0) > 0" class="pool-account-list">
      <div v-for="acct in auth?.accounts ?? []" :key="acct.uid" class="pool-account-card">
        <div class="row space-between" style="flex-wrap: wrap; gap: 8px">
          <div class="row" style="gap: 6px; flex-wrap: wrap">
            <strong class="small">{{
              acct.email || acct.name || acct.account_id || acct.uid
            }}</strong>
            <span class="badge" :class="acct.status === 'active' ? 'ok' : 'danger'">
              {{ acct.status === 'active' ? '有效' : '过期' }}
            </span>
            <span v-if="acct.source" class="badge">{{ acct.source }}</span>
            <span v-if="acct.quota?.plan" class="badge accent">{{ acct.quota.plan }}</span>
          </div>
          <div class="row" style="gap: 6px; flex-wrap: wrap">
            <button
              type="button"
              class="ghost sm"
              :disabled="busyUid === acct.uid"
              @click="runCheckin(acct.uid)"
            >
              领取
            </button>
            <button
              type="button"
              class="ghost sm"
              title="后台会自动续期，点击可立即刷新令牌与套餐状态"
              :disabled="busyUid === acct.uid"
              @click="refreshAccount(acct.uid)"
            >
              刷新
            </button>
            <button
              type="button"
              class="ghost sm"
              :disabled="busyUid === acct.uid"
              @click="startEditProxy(acct)"
            >
              代理
            </button>
            <button
              type="button"
              class="ghost danger sm"
              :disabled="busyUid === acct.uid"
              @click="removeAccount(acct)"
            >
              移除
            </button>
          </div>
        </div>
        <div class="pool-account-meta">
          <span
            >UID <code>{{ acct.uid }}</code></span
          >
          <span v-if="acct.expires_at">· 令牌到期 {{ formatExpiry(acct.expires_at) }}</span>
          <span v-if="acct.proxy_url"
            >· 代理 <code>{{ acct.proxy_url }}</code></span
          >
          <span v-if="acct.last_checkin_date">
            · 最近领取 {{ acct.last_checkin_date }}
            <template v-if="acct.last_checkin_message"
              >（{{ acct.last_checkin_message }}）</template
            >
          </span>
        </div>
        <div v-if="acct.quota?.windows?.length" class="pool-account-meta">
          <span v-for="w in acct.quota.windows" :key="`${w.unit}:${w.span_seconds}`">
            {{ w.name }}：
            <template v-if="w.limit">
              {{ w.amount ?? 0 }} / {{ w.limit }} {{ w.unit === 'tokens' ? 'tokens' : '次' }}（{{
                Math.round(w.used_pct)
              }}%）
            </template>
            <template v-else>{{ Math.round(w.used_pct) }}%</template>
          </span>
          <span v-if="acct.quota.expires_at">
            · 套餐到期 {{ new Date(acct.quota.expires_at).toLocaleString() }}
          </span>
        </div>
        <p v-if="acct.last_error" class="small status-bad">{{ acct.last_error }}</p>
        <div v-if="editingProxyUid === acct.uid" class="row" style="gap: 6px; margin-top: 2px">
          <label :for="`atomcode-proxy-${instanceId}-${acct.uid}`" class="visually-hidden">
            账号代理地址
          </label>
          <input
            :id="`atomcode-proxy-${instanceId}-${acct.uid}`"
            v-model="editingProxyValue"
            type="text"
            placeholder="http://127.0.0.1:7890（留空清除）"
            style="flex: 1"
          />
          <button type="button" class="primary sm" @click="saveProxy(acct.uid)">保存</button>
          <button type="button" class="ghost sm" @click="cancelEditProxy">取消</button>
        </div>
      </div>
    </div>
  </div>
</template>
