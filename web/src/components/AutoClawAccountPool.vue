<script setup lang="ts">
import { ref } from 'vue';
import { api } from '../api';
import type { AutoClawAccountView, AutoClawAuthView } from '../types';
import { confirmAction } from '../utils/confirm';
import { errorMessage } from '../utils/error';
import AppIcon from './AppIcon.vue';

const props = defineProps<{
  instanceId: number;
  instanceName: string;
  auth?: AutoClawAuthView | undefined;
}>();

const emit = defineEmits<{
  updated: [auth: AutoClawAuthView];
}>();

type LoginMode = 'sms' | 'token';

const activeForm = ref<LoginMode | ''>('');
const smsPhone = ref('');
const smsProxyUrl = ref('');
const smsChallengeId = ref('');
const smsPhoneMask = ref('');
const smsCode = ref('');
const smsSending = ref(false);
const smsVerifying = ref(false);

const accessToken = ref('');
const refreshToken = ref('');
const tokenProxyUrl = ref('');
const tokenSaving = ref(false);

const busyUid = ref('');
const errorText = ref('');
const noticeText = ref('');

const editingProxyUid = ref('');
const editingProxyValue = ref('');

function resetForms(): void {
  smsPhone.value = '';
  smsProxyUrl.value = '';
  smsChallengeId.value = '';
  smsPhoneMask.value = '';
  smsCode.value = '';
  accessToken.value = '';
  refreshToken.value = '';
  tokenProxyUrl.value = '';
}

function toggleForm(mode: LoginMode): void {
  errorText.value = '';
  noticeText.value = '';
  if (activeForm.value === mode) {
    activeForm.value = '';
    resetForms();
    return;
  }
  resetForms();
  activeForm.value = mode;
}

async function sendSmsCode(): Promise<void> {
  errorText.value = '';
  noticeText.value = '';
  smsSending.value = true;
  try {
    const res = await api<{ challenge_id: string; phone_mask: string; expires_in: number }>(
      `/instances/${props.instanceId}/autoclaw/sms/send`,
      {
        method: 'POST',
        body: JSON.stringify({
          phone: smsPhone.value.trim(),
          proxy_url: smsProxyUrl.value.trim(),
        }),
      },
    );
    smsChallengeId.value = res.challenge_id;
    smsPhoneMask.value = res.phone_mask;
    noticeText.value = `验证码已发送到 ${res.phone_mask}，请在 5 分钟内输入验证码。`;
  } catch (err: unknown) {
    errorText.value = errorMessage(err);
  } finally {
    smsSending.value = false;
  }
}

async function verifySmsCode(): Promise<void> {
  errorText.value = '';
  noticeText.value = '';
  smsVerifying.value = true;
  try {
    const auth = await api<AutoClawAuthView>(`/instances/${props.instanceId}/autoclaw/sms/verify`, {
      method: 'POST',
      body: JSON.stringify({
        challenge_id: smsChallengeId.value,
        code: smsCode.value.trim(),
      }),
    });
    emit('updated', auth);
    noticeText.value = '短信登录成功，已加入账号池。';
    activeForm.value = '';
    resetForms();
  } catch (err: unknown) {
    errorText.value = errorMessage(err);
  } finally {
    smsVerifying.value = false;
  }
}

async function submitToken(): Promise<void> {
  errorText.value = '';
  noticeText.value = '';
  tokenSaving.value = true;
  try {
    const auth = await api<AutoClawAuthView>(`/instances/${props.instanceId}/autoclaw/token`, {
      method: 'POST',
      body: JSON.stringify({
        access_token: accessToken.value.trim(),
        refresh_token: refreshToken.value.trim(),
        proxy_url: tokenProxyUrl.value.trim(),
      }),
    });
    emit('updated', auth);
    noticeText.value = 'accessToken 验证成功，已加入账号池。';
    activeForm.value = '';
    resetForms();
  } catch (err: unknown) {
    errorText.value = errorMessage(err);
  } finally {
    tokenSaving.value = false;
  }
}

async function checkin(uid: string): Promise<void> {
  errorText.value = '';
  noticeText.value = '';
  busyUid.value = uid;
  try {
    const res = await api<{
      result: { outcome: string; message: string };
      autoclaw_auth: AutoClawAuthView;
    }>(`/instances/${props.instanceId}/autoclaw/accounts/checkin`, {
      method: 'POST',
      body: JSON.stringify({ uid }),
    });
    emit('updated', res.autoclaw_auth);
    if (res.result.outcome === 'failed') {
      errorText.value = res.result.message || '签到失败';
    } else {
      noticeText.value = res.result.message || '签到完成';
    }
  } catch (err: unknown) {
    errorText.value = errorMessage(err);
  } finally {
    busyUid.value = '';
  }
}

async function refreshAccount(uid: string): Promise<void> {
  errorText.value = '';
  noticeText.value = '';
  busyUid.value = uid;
  try {
    const auth = await api<AutoClawAuthView>(
      `/instances/${props.instanceId}/autoclaw/accounts/refresh`,
      {
        method: 'POST',
        body: JSON.stringify({ uid }),
      },
    );
    emit('updated', auth);
    noticeText.value = '已刷新令牌与积分余额。';
  } catch (err: unknown) {
    errorText.value = errorMessage(err);
  } finally {
    busyUid.value = '';
  }
}

function openProxyEdit(acct: AutoClawAccountView): void {
  editingProxyUid.value = acct.uid;
  editingProxyValue.value = acct.proxy_has_auth ? '' : (acct.proxy_url ?? '');
}

async function saveProxy(uid: string): Promise<void> {
  errorText.value = '';
  noticeText.value = '';
  busyUid.value = uid;
  try {
    const auth = await api<AutoClawAuthView>(
      `/instances/${props.instanceId}/autoclaw/accounts/proxy`,
      {
        method: 'POST',
        body: JSON.stringify({ uid, proxy_url: editingProxyValue.value.trim() }),
      },
    );
    emit('updated', auth);
    editingProxyUid.value = '';
    editingProxyValue.value = '';
    noticeText.value = '已更新账号代理。';
  } catch (err: unknown) {
    errorText.value = errorMessage(err);
  } finally {
    busyUid.value = '';
  }
}

async function removeAccount(acct: AutoClawAccountView): Promise<void> {
  const label = acct.display_name || acct.phone_mask || acct.uid;
  const ok = confirmAction(`确定从「${props.instanceName}」移除账号 ${label}？`);
  if (!ok) {
    return;
  }
  errorText.value = '';
  noticeText.value = '';
  busyUid.value = acct.uid;
  try {
    const auth = await api<AutoClawAuthView>(
      `/instances/${props.instanceId}/autoclaw/accounts/delete`,
      {
        method: 'POST',
        body: JSON.stringify({ uid: acct.uid }),
      },
    );
    emit('updated', auth);
    noticeText.value = `已移除账号 ${label}。`;
  } catch (err: unknown) {
    errorText.value = errorMessage(err);
  } finally {
    busyUid.value = '';
  }
}

function formatWallets(acct: AutoClawAccountView): string {
  const w = acct.wallets;
  if (!w) {
    return '积分未读取';
  }
  let text = `积分 ${Math.round(w.total_balance)}`;
  if (w.wallets && w.wallets.length > 0) {
    const details = w.wallets
      .map((item) => `${item.name || item.scope || '钱包'} ${Math.round(item.balance)}`)
      .join(' · ');
    text += `（${details}）`;
  }
  if (w.expiring_at && w.expiring_amount && w.expiring_amount > 0) {
    text += ` · 将过期 ${Math.round(w.expiring_amount)}`;
  }
  return text;
}
</script>

<template>
  <div class="pool-panel">
    <div class="pool-panel-head">
      <div class="row" style="gap: 8px; flex-wrap: wrap">
        <span class="pool-panel-title">AutoClaw 国内账号池</span>
        <span class="badge" :class="(props.auth?.accounts.length ?? 0) > 0 ? 'ok' : 'off'">
          {{ props.auth?.accounts.length ?? 0 }} 个账号
        </span>
      </div>
      <div class="row" style="gap: 6px; flex-wrap: wrap">
        <button type="button" class="ghost sm" @click="toggleForm('token')">
          {{ activeForm === 'token' ? '收起' : '粘贴 Token' }}
        </button>
        <button type="button" class="primary sm" @click="toggleForm('sms')">
          <AppIcon name="plus" :size="13" />
          <span>{{ activeForm === 'sms' ? '收起' : '短信登录' }}</span>
        </button>
      </div>
    </div>

    <p v-if="errorText" class="small status-bad" role="alert">{{ errorText }}</p>
    <p v-if="noticeText" class="small status-ok" role="status">{{ noticeText }}</p>

    <div v-if="activeForm === 'sms'" class="pool-subcard">
      <div v-if="!smsChallengeId" class="form-grid">
        <div class="field">
          <label :for="`autoclaw-phone-${props.instanceId}`">手机号（+86）</label>
          <input
            :id="`autoclaw-phone-${props.instanceId}`"
            v-model="smsPhone"
            type="text"
            placeholder="13800138000"
          />
        </div>
        <div class="field">
          <label :for="`autoclaw-sms-proxy-${props.instanceId}`">代理地址（可选）</label>
          <input
            :id="`autoclaw-sms-proxy-${props.instanceId}`"
            v-model="smsProxyUrl"
            type="text"
            placeholder="http://127.0.0.1:7890"
          />
        </div>
        <div class="row span-2" style="gap: 6px">
          <button
            type="button"
            class="primary sm"
            :disabled="smsSending || !smsPhone.trim()"
            @click="sendSmsCode"
          >
            {{ smsSending ? '发送中…' : '获取验证码' }}
          </button>
        </div>
      </div>

      <div v-else class="form-grid">
        <div class="field span-2">
          <label :for="`autoclaw-code-${props.instanceId}`">
            验证码（已发送至 {{ smsPhoneMask }}）
          </label>
          <input
            :id="`autoclaw-code-${props.instanceId}`"
            v-model="smsCode"
            type="text"
            placeholder="请输入收到的短信验证码"
          />
        </div>
        <div class="row span-2" style="gap: 6px">
          <button
            type="button"
            class="primary sm"
            :disabled="smsVerifying || !smsCode.trim()"
            @click="verifySmsCode"
          >
            {{ smsVerifying ? '验证中…' : '确认登录' }}
          </button>
          <button type="button" class="ghost sm" @click="smsChallengeId = ''">重发</button>
        </div>
      </div>
    </div>

    <div v-if="activeForm === 'token'" class="pool-subcard">
      <div class="form-grid">
        <div class="field span-2">
          <label :for="`autoclaw-at-${props.instanceId}`">accessToken（必填）</label>
          <input
            :id="`autoclaw-at-${props.instanceId}`"
            v-model="accessToken"
            type="password"
            placeholder="自动剥离 Bearer 前缀"
          />
        </div>
        <div class="field">
          <label :for="`autoclaw-rt-${props.instanceId}`">refreshToken（可选）</label>
          <input
            :id="`autoclaw-rt-${props.instanceId}`"
            v-model="refreshToken"
            type="password"
            placeholder="留空则到期后需重新粘贴"
          />
        </div>
        <div class="field">
          <label :for="`autoclaw-tok-proxy-${props.instanceId}`">代理地址（可选）</label>
          <input
            :id="`autoclaw-tok-proxy-${props.instanceId}`"
            v-model="tokenProxyUrl"
            type="text"
            placeholder="http://127.0.0.1:7890"
          />
        </div>
        <div class="row span-2" style="gap: 6px">
          <button
            type="button"
            class="primary sm"
            :disabled="tokenSaving || !accessToken.trim()"
            @click="submitToken"
          >
            {{ tokenSaving ? '验证中…' : '验证并添加' }}
          </button>
        </div>
      </div>
    </div>

    <div v-if="(props.auth?.accounts.length ?? 0) === 0" class="field-hint">
      暂无已登录账号，请点击右上角「短信登录」或「粘贴 Token」添加 AutoClaw 国内账号。
    </div>

    <div v-else class="pool-account-list">
      <div v-for="acct in props.auth?.accounts ?? []" :key="acct.uid" class="pool-account-card">
        <div class="row space-between" style="gap: 8px; flex-wrap: wrap">
          <div class="row" style="gap: 6px; flex-wrap: wrap">
            <strong class="small">{{ acct.display_name || acct.phone_mask || acct.uid }}</strong>
            <span v-if="acct.session_dead" class="badge danger">已失效</span>
            <span v-else class="badge ok">正常</span>
            <span v-if="!acct.has_refresh_token" class="badge off">无 RT</span>
          </div>
          <div class="row" style="gap: 6px; flex-wrap: wrap">
            <button
              type="button"
              class="ghost sm"
              :disabled="busyUid === acct.uid"
              @click="checkin(acct.uid)"
            >
              {{ busyUid === acct.uid ? '处理中…' : '签到' }}
            </button>
            <button
              type="button"
              class="ghost sm"
              title="后台会自动续期，点击可立即刷新令牌与余额"
              :disabled="busyUid === acct.uid || !acct.has_refresh_token"
              @click="refreshAccount(acct.uid)"
            >
              刷新
            </button>
            <button type="button" class="ghost sm" @click="openProxyEdit(acct)">代理</button>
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
          <span>{{ formatWallets(acct) }}</span>
          <span v-if="acct.proxy_url"
            >· 代理 <code>{{ acct.proxy_url }}</code></span
          >
          <span v-if="acct.last_checkin_date">
            · 最近签到 {{ acct.last_checkin_date }}（{{
              acct.last_checkin_message || acct.last_checkin_outcome
            }}）
          </span>
        </div>
        <div v-if="acct.session_dead && acct.dead_reason" class="small status-bad">
          {{ acct.dead_reason }}
        </div>

        <div v-if="editingProxyUid === acct.uid" class="row" style="gap: 6px; margin-top: 2px">
          <label :for="`autoclaw-edit-proxy-${acct.uid}`" class="visually-hidden">账号代理</label>
          <input
            :id="`autoclaw-edit-proxy-${acct.uid}`"
            v-model="editingProxyValue"
            type="text"
            style="flex: 1"
            placeholder="http/https/socks5 代理地址（留空清除）"
          />
          <button
            type="button"
            class="primary sm"
            :disabled="busyUid === acct.uid"
            @click="saveProxy(acct.uid)"
          >
            保存
          </button>
          <button type="button" class="ghost sm" @click="editingProxyUid = ''">取消</button>
        </div>
      </div>
    </div>
  </div>
</template>
