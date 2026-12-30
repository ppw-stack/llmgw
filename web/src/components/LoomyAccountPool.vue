<script setup lang="ts">
import { ref } from 'vue';
import { api } from '../api';
import type { LoomyAccountView, LoomyAuthView } from '../types';
import { confirmAction } from '../utils/confirm';
import { errorMessage } from '../utils/error';
import AppIcon from './AppIcon.vue';

const props = defineProps<{
  instanceId: number;
  instanceName: string;
  auth?: LoomyAuthView | undefined;
}>();

const emit = defineEmits<{
  updated: [auth: LoomyAuthView];
}>();

const showSmsForm = ref(false);
const smsPhone = ref('');
const smsProxyUrl = ref('');
const smsChallengeId = ref('');
const smsPhoneMask = ref('');
const smsCode = ref('');
const smsSending = ref(false);
const smsVerifying = ref(false);
const refreshing = ref(false);
const checking = ref(false);
const busyUid = ref('');
const errorText = ref('');
const noticeText = ref('');

const editingProxyUid = ref('');
const editingProxyValue = ref('');

function resetSmsForm(): void {
  smsPhone.value = '';
  smsProxyUrl.value = '';
  smsChallengeId.value = '';
  smsPhoneMask.value = '';
  smsCode.value = '';
}

function toggleSmsForm(): void {
  showSmsForm.value = !showSmsForm.value;
  errorText.value = '';
  noticeText.value = '';
  if (!showSmsForm.value) {
    resetSmsForm();
  }
}

async function sendSmsCode(): Promise<void> {
  errorText.value = '';
  noticeText.value = '';
  smsSending.value = true;
  try {
    const res = await api<{ challenge_id: string; phone_mask: string; expires_in: number }>(
      `/instances/${props.instanceId}/loomy/sms/send`,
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
    noticeText.value = `验证码已发送到 ${res.phone_mask}，请在 5 分钟内输入 6 位验证码。`;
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
    const auth = await api<LoomyAuthView>(`/instances/${props.instanceId}/loomy/sms/verify`, {
      method: 'POST',
      body: JSON.stringify({
        challenge_id: smsChallengeId.value,
        code: smsCode.value.trim(),
      }),
    });
    emit('updated', auth);
    noticeText.value = '短信登录成功，已加入账号池。';
    showSmsForm.value = false;
    resetSmsForm();
  } catch (err: unknown) {
    errorText.value = errorMessage(err);
  } finally {
    smsVerifying.value = false;
  }
}

async function refreshPoints(): Promise<void> {
  errorText.value = '';
  noticeText.value = '';
  refreshing.value = true;
  try {
    const auth = await api<LoomyAuthView>(`/instances/${props.instanceId}/loomy/refresh`, {
      method: 'POST',
    });
    emit('updated', auth);
    noticeText.value = '已刷新账号池积分。';
  } catch (err: unknown) {
    errorText.value = errorMessage(err);
  } finally {
    refreshing.value = false;
  }
}

async function checkin(uid = ''): Promise<void> {
  errorText.value = '';
  noticeText.value = '';
  if (uid) {
    busyUid.value = uid;
  } else {
    checking.value = true;
  }
  try {
    const res = await api<{
      results: { outcome: string; message: string }[];
      auth: LoomyAuthView;
    }>(`/instances/${props.instanceId}/loomy/checkin`, {
      method: 'POST',
      body: JSON.stringify({ uid }),
    });
    emit('updated', res.auth);
    const first = res.results[0];
    if (res.results.length === 1 && first) {
      if (first.outcome === 'done') {
        noticeText.value = first.message;
      } else {
        errorText.value = first.message;
      }
    } else {
      const done = res.results.filter((item) => item.outcome === 'done').length;
      noticeText.value = `已完成签到：${done}/${res.results.length} 个账号确认成功。`;
    }
  } catch (err: unknown) {
    errorText.value = errorMessage(err);
  } finally {
    checking.value = false;
    busyUid.value = '';
  }
}

function openProxyEdit(acct: LoomyAccountView): void {
  editingProxyUid.value = acct.uid;
  editingProxyValue.value = acct.proxy_has_auth ? '' : (acct.proxy_url ?? '');
}

async function saveProxy(uid: string): Promise<void> {
  errorText.value = '';
  noticeText.value = '';
  busyUid.value = uid;
  try {
    const auth = await api<LoomyAuthView>(
      `/instances/${props.instanceId}/loomy/accounts/${encodeURIComponent(uid)}/proxy`,
      {
        method: 'PUT',
        body: JSON.stringify({ proxy_url: editingProxyValue.value.trim() }),
      },
    );
    emit('updated', auth);
    editingProxyUid.value = '';
    editingProxyValue.value = '';
    noticeText.value = '已更新账号代理配置。';
  } catch (err: unknown) {
    errorText.value = errorMessage(err);
  } finally {
    busyUid.value = '';
  }
}

async function removeAccount(acct: LoomyAccountView): Promise<void> {
  if (!confirmAction(`确定从接入点「${props.instanceName}」移除账号 ${acct.phone_mask}？`)) {
    return;
  }
  errorText.value = '';
  noticeText.value = '';
  busyUid.value = acct.uid;
  try {
    const auth = await api<LoomyAuthView>(
      `/instances/${props.instanceId}/loomy/accounts/${encodeURIComponent(acct.uid)}`,
      { method: 'DELETE' },
    );
    emit('updated', auth);
    noticeText.value = `已移除账号 ${acct.phone_mask}。`;
  } catch (err: unknown) {
    errorText.value = errorMessage(err);
  } finally {
    busyUid.value = '';
  }
}

function formatPoints(acct: LoomyAccountView): string {
  const pts = acct.points;
  if (!pts) {
    return '积分未查询';
  }
  const parts: string[] = [];
  if (pts.has_daily) {
    if (pts.has_daily_limit && pts.daily_limit !== undefined) {
      parts.push(`每日剩余 ${Math.round(pts.daily_remaining)} / ${Math.round(pts.daily_limit)}`);
    } else {
      parts.push(`每日剩余 ${Math.round(pts.daily_remaining)}`);
    }
  }
  if (pts.has_permanent) {
    parts.push(`永久 ${Math.round(pts.permanent)}`);
  }
  return parts.length ? parts.join(' · ') : '暂无余额';
}
</script>

<template>
  <div class="quota-box loomy-pool">
    <div class="row space-between loomy-header">
      <div class="row loomy-title-group">
        <span class="quota-title">Loomy 账号池</span>
        <span class="badge" :class="(props.auth?.accounts.length ?? 0) > 0 ? 'ok' : ''">
          {{ props.auth?.accounts.length ?? 0 }} 个账号
        </span>
      </div>
      <div class="row loomy-actions">
        <button type="button" class="ghost sm" :disabled="refreshing" @click="refreshPoints">
          <AppIcon name="refresh" :size="13" />
          <span>{{ refreshing ? '刷新中…' : '刷新积分' }}</span>
        </button>
        <button
          type="button"
          class="ghost sm"
          :disabled="checking || (props.auth?.accounts.length ?? 0) === 0"
          @click="checkin('')"
        >
          <AppIcon name="check" :size="13" />
          <span>{{ checking ? '签到中…' : '全部签到' }}</span>
        </button>
        <button type="button" class="ghost sm" @click="toggleSmsForm">
          <AppIcon name="plus" :size="13" />
          <span>{{ showSmsForm ? '收起' : '短信登录' }}</span>
        </button>
      </div>
    </div>

    <p v-if="errorText" class="loomy-msg loomy-err">{{ errorText }}</p>
    <p v-else-if="noticeText" class="loomy-msg loomy-ok">{{ noticeText }}</p>

    <div v-if="showSmsForm" class="loomy-sms-card">
      <div v-if="!smsChallengeId" class="loomy-form-grid">
        <div class="loomy-field">
          <label :for="`loomy-phone-${props.instanceId}`">手机号</label>
          <input
            :id="`loomy-phone-${props.instanceId}`"
            v-model="smsPhone"
            type="text"
            placeholder="11 位中国大陆手机号"
          />
        </div>
        <div class="loomy-field">
          <label :for="`loomy-proxy-${props.instanceId}`">账号代理（可选）</label>
          <input
            :id="`loomy-proxy-${props.instanceId}`"
            v-model="smsProxyUrl"
            type="text"
            placeholder="留空继承实例代理"
          />
        </div>
        <div class="row loomy-sms-actions">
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

      <div v-else class="loomy-form-grid">
        <div class="loomy-field">
          <label :for="`loomy-code-${props.instanceId}`">
            验证码（已发送至 {{ smsPhoneMask }}）
          </label>
          <input
            :id="`loomy-code-${props.instanceId}`"
            v-model="smsCode"
            type="text"
            maxlength="6"
            placeholder="请输入 6 位数字验证码"
          />
        </div>
        <div class="row loomy-sms-actions">
          <button
            type="button"
            class="primary sm"
            :disabled="smsVerifying || smsCode.trim().length !== 6"
            @click="verifySmsCode"
          >
            {{ smsVerifying ? '验证中…' : '确认登录' }}
          </button>
          <button type="button" class="ghost sm" @click="smsChallengeId = ''">重发</button>
        </div>
      </div>
    </div>

    <div v-if="(props.auth?.accounts.length ?? 0) === 0" class="muted loomy-empty">
      暂无已登录账号，请点击「短信登录」添加 Loomy 账号（14 天会话，失效后需重新短信登录）。
    </div>

    <div v-else class="loomy-account-list">
      <div v-for="acct in props.auth?.accounts ?? []" :key="acct.uid" class="loomy-account-row">
        <div class="row space-between loomy-account-top">
          <div class="row loomy-account-id">
            <strong>{{ acct.phone_mask }}</strong>
            <span v-if="acct.session_dead" class="badge bad">已失效</span>
            <span v-else class="badge ok">正常</span>
          </div>
          <div class="row loomy-actions">
            <button
              type="button"
              class="ghost sm"
              :disabled="busyUid === acct.uid"
              @click="checkin(acct.uid)"
            >
              {{ busyUid === acct.uid ? '处理中…' : '签到' }}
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

        <div class="muted loomy-account-meta">
          <span>{{ formatPoints(acct) }}</span>
          <span v-if="acct.proxy_url">· 代理 {{ acct.proxy_url }}</span>
          <span v-if="acct.last_checkin_date">
            · 最近签到 {{ acct.last_checkin_date }}（{{
              acct.last_checkin_outcome === 'done' ? '已确认' : '失败'
            }}）
          </span>
        </div>
        <div v-if="acct.session_dead && acct.dead_reason" class="loomy-err loomy-inline-note">
          {{ acct.dead_reason }}
        </div>

        <div v-if="editingProxyUid === acct.uid" class="row loomy-inline-edit">
          <label :for="`loomy-edit-proxy-${acct.uid}`" class="sr-only">账号代理</label>
          <input
            :id="`loomy-edit-proxy-${acct.uid}`"
            v-model="editingProxyValue"
            type="text"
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

<style scoped>
.loomy-pool {
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.loomy-header {
  gap: 8px;
  flex-wrap: wrap;
}

.loomy-title-group {
  gap: 8px;
  align-items: center;
}

.loomy-actions {
  gap: 6px;
  flex-wrap: wrap;
}

.loomy-sms-card {
  padding: 10px 12px;
  border: 1px solid var(--border);
  border-radius: 8px;
  background: var(--bg-soft, var(--surface));
}

.loomy-form-grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(180px, 1fr));
  gap: 8px;
  align-items: end;
}

.loomy-field {
  display: flex;
  flex-direction: column;
  gap: 4px;
}

.loomy-field label {
  font-size: 12px;
  color: var(--text-muted);
}

.loomy-sms-actions {
  gap: 6px;
}

.loomy-account-list {
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.loomy-account-row {
  padding: 8px 10px;
  border: 1px solid var(--border);
  border-radius: 8px;
  display: flex;
  flex-direction: column;
  gap: 4px;
}

.loomy-account-top {
  gap: 8px;
  flex-wrap: wrap;
}

.loomy-account-id {
  gap: 6px;
  align-items: center;
  flex-wrap: wrap;
}

.loomy-account-meta {
  font-size: 12px;
  display: flex;
  gap: 6px;
  flex-wrap: wrap;
}

.loomy-inline-edit {
  gap: 6px;
  margin-top: 4px;
}

.loomy-inline-edit input {
  flex: 1;
}

.loomy-inline-note {
  font-size: 12px;
}

.loomy-msg {
  font-size: 12px;
  margin: 0;
}

.loomy-err {
  color: var(--danger, #dc2626);
}

.loomy-ok {
  color: var(--ok, #16a34a);
}

.loomy-empty {
  font-size: 12px;
}

.sr-only {
  position: absolute;
  width: 1px;
  height: 1px;
  padding: 0;
  margin: -1px;
  overflow: hidden;
  clip: rect(0, 0, 0, 0);
  white-space: nowrap;
  border: 0;
}
</style>
