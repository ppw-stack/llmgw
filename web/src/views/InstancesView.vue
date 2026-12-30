<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref } from 'vue';
import { api, formatMs, formatTime } from '../api';
import AppIcon from '../components/AppIcon.vue';
import AccountPoolDrawer from '../components/AccountPoolDrawer.vue';
import BaseModal from '../components/BaseModal.vue';
import CopyButton from '../components/CopyButton.vue';
import AtomCodeAccountPool from '../components/AtomCodeAccountPool.vue';
import AutoClawAccountPool from '../components/AutoClawAccountPool.vue';
import LoomyAccountPool from '../components/LoomyAccountPool.vue';
import type {
  EndpointTestStatus,
  Instance,
  InstanceEndpoint,
  InstancePayload,
  InstancePreset,
  InstanceTestPayload,
  InstanceTestResponse,
  ModelTestResponse,
  AtomCodeAuthView,
  AutoClawAuthView,
  LoomyAuthView,
  MiniMaxCodeAuthView,
  Model,
  PresetModelCandidate,
  PresetModelCandidates,
  QuotaCredits,
  QuotaReport,
  QuotaReports,
  QuotaWindow,
  WorkBuddyAccountView,
  WorkBuddyAuthView,
  WorkBuddyCheckinStatus,
  WorkBuddyCreditsInfo,
  WorkBuddyDeviceTokenConfigResponse,
  WorkBuddyDeviceTokenStatusView,
  WorkBuddyLoginResponse,
  WorkBuddyTravelStatus,
} from '../types';
import { confirmAction } from '../utils/confirm';
import { errorMessage } from '../utils/error';
import { showToast } from '../utils/toast';

type InstanceMode = 'builtin' | 'custom';

/** 额度轮询间隔与倒计时刷新间隔。 */
const QUOTA_POLL_MS = 60_000;
const QUOTA_TICK_MS = 30_000;

/** 表单里的一行端点。 */
interface EndpointRow {
  protocol: InstanceEndpoint['protocol'];
  base_url: string;
}

/** 新增 / 编辑上游接入点的表单状态。 */
interface InstanceForm {
  id: number | null;
  mode: InstanceMode;
  name: string;
  preset: string;
  apiKey: string;
  keyHint: string;
  endpoints: EndpointRow[];
  modelsText: string;
  /** 是否放行指向 loopback / 内网 / 云元数据地址的上游 */
  allowPrivateUpstream: boolean;
  /** 上游要求会话粘性时使用的请求头名；留空表示用内置端点的默认值 */
  sessionHeader: string;
  /** 额外触发候选切换的状态码，逗号分隔 */
  failoverStatuses: string;
  /** 可选网络代理地址；编辑含密码的存量代理时留空表示保留原值 */
  proxyUrl: string;
  /** 存量代理的脱敏展示值 */
  proxyUrlHint: string;
  /** 存量代理是否包含密码 */
  proxyHasAuth: boolean;
  /** 编辑含密码的存量代理时，勾选表示清空已有代理 */
  clearProxy: boolean;
  /** magpie 网关管理页面地址；仅 magpie 预设接入点可填 */
  magpieWebUrl: string;
  /** magpie 管理页面的 Key；编辑时留空表示保留已保存的 Key */
  magpieWebKey: string;
  /** 存量 Key 的脱敏展示值 */
  magpieWebKeyHint: string;
  /** 存量管理页面地址，用于判断地址是否被修改 */
  magpieWebStoredUrl: string;
  /** WorkBuddy 每日自动签到 */
  workBuddyAutoCheckin: boolean;
  /** WorkBuddy 自动派猫猫旅行 */
  workBuddyAutoTravel: boolean;
  /** MiniMax Code 每日自动签到 */
  miniMaxCodeAutoCheckin: boolean;
  /** Trae CN 每日自动签到 */
  traeAutoCheckin: boolean;
  /** Loomy 每日自动签到 */
  loomyAutoCheckin: boolean;
  /** AtomCode 每日自动领取/签到 */
  atomCodeAutoCheckin: boolean;
  /** AutoClaw CN 每日自动签到 */
  autoClawAutoCheckin: boolean;
  maxFails: string;
  cooldownSecs: string;
  timeoutSecs: string;
}

const instances = ref<Instance[]>([]);
const models = ref<Model[]>([]);
const presets = ref<InstancePreset[]>([]);
const loading = ref(true);
const error = ref('');
const editing = ref<InstanceForm | null>(null);
const saving = ref(false);
const showApiKey = ref(false);
const candidates = ref<PresetModelCandidate[]>([]);
const candidateSearch = ref('');
const candidatesLoading = ref(false);
const candidatesWarning = ref('');
const candidatesError = ref('');

/** 接入点连通性测试状态：按接入点 id 索引。 */
const testingIds = ref<Record<number, boolean>>({});
const testResults = ref<Record<number, InstanceTestResponse>>({});
const testErrors = ref<Record<number, string>>({});
const modelTestResults = ref<Record<number, Record<string, ModelTestResponse>>>({});
const modelTestingKeys = ref<Record<string, boolean>>({});

/** MiniMax Code 手动签到进行中：按接入点 id 索引。 */
const mmChecking = ref<Record<number, boolean>>({});
/** Trae CN 手动签到与登录轮询状态：按接入点 id 索引。 */
const traeChecking = ref<Record<number, boolean>>({});
const traeLoggingIn = ref<Record<number, boolean>>({});
const traeCallbackURLs = ref<Record<number, string>>({});
const traeSubmittingCallback = ref<Record<number, boolean>>({});
const traePollTimers = new Map<number, number>();
/** MiniMax Code OAuth 登录操作进行中：按接入点 id 索引。 */
const mmAuthBusy = ref<Record<number, boolean>>({});
const mmPollTimers = new Map<number, number>();

/** WorkBuddy 登录：发起中 / 刷新与退出进行中 / 错误 / 轮询定时器 / 账号级代理编辑。 */
const wbStarting = ref<Record<number, boolean>>({});
const wbBusy = ref<Record<number, boolean>>({});
const wbErrors = ref<Record<number, string>>({});
const wbLoginProxy = ref<Record<number, string>>({});
const wbProxyEditor = ref<{
  instanceId: number;
  uid: string;
  value: string;
  hasAuth: boolean;
} | null>(null);
const wbDeviceTokenAccountEditor = ref<{
  instanceId: number;
  uid: string;
  profile: string;
  token: string;
  ttlSeconds: string;
} | null>(null);
const wbDeviceTokenModal = ref<{
  instanceId: number;
  instanceName: string;
  sdkEnabled: boolean;
  sdkIntervalSecs: string;
  clientPlatform: string;
  feederUrl: string;
  feederApiKey: string;
  feederHasKey: boolean;
  clearFeederApiKey: boolean;
  feederDefaultProfile: string;
  feederIntervalSecs: string;
  allowPrivateFeeder: boolean;
  hasPushToken: boolean;
  generatedPushToken: string;
  pushTokenBusy: boolean;
  pushToken: string;
  pushTtlSeconds: string;
  saving: boolean;
  pushing: boolean;
  error: string;
} | null>(null);
const wbDeviceTokenBusy = ref<Record<number, boolean>>({});
const wbPollTimers = new Map<number, number>();
const wbDeviceTokenPollTimers = new Map<number, number>();
const wbDeviceTokenPollErrors = new Map<number, number>();
const WB_DEVICE_TOKEN_POLL_MAX_ERRORS = 5;

/** 弹窗草稿连通性测试状态。 */
const draftTesting = ref(false);
const draftTestResult = ref<InstanceTestResponse | null>(null);
const draftTestError = ref('');

/** 上游套餐额度：按接入点 id 索引。 */
const quotaReports = ref<QuotaReport[]>([]);
const quotaError = ref('');
/** 当前时间，用于倒计时。 */
const now = ref(Date.now());

/** 正在查看管理页面的 magpie 接入点。 */
const magpieWebOpen = ref<Instance | null>(null);

/** 当前打开「管理账号」右侧抽屉的接入点 ID。 */
const accountDrawerId = ref<number | null>(null);

/** 采用账号池（OAuth / 短信 / 浏览器授权）且无需 API Key 的内置预设。 */
const ACCOUNT_POOL_PRESETS = new Set([
  'workbuddy',
  'minimax-code',
  'trae-cn',
  'loomy',
  'atomcode',
  'autoclaw-cn',
]);

function isAccountPoolPresetId(id?: string): boolean {
  return Boolean(id && ACCOUNT_POOL_PRESETS.has(id));
}

function isAccountPoolInstance(inst: Instance): boolean {
  return isAccountPoolPresetId(inst.preset);
}

function accountPoolCount(inst: Instance): number {
  switch (inst.preset) {
    case 'workbuddy':
      return inst.workbuddy_auth?.accounts.length ?? 0;
    case 'minimax-code':
      return inst.minimax_code_auth?.accounts.length ?? 0;
    case 'trae-cn':
      return inst.trae_auth?.accounts.length ?? 0;
    case 'loomy':
      return inst.loomy_auth?.accounts.length ?? 0;
    case 'atomcode':
      return inst.atomcode_auth?.accounts.length ?? 0;
    case 'autoclaw-cn':
      return inst.autoclaw_auth?.accounts.length ?? 0;
    default:
      return 0;
  }
}

const activeDrawerInstance = computed<Instance | null>(() => {
  if (accountDrawerId.value === null) {
    return null;
  }
  return instances.value.find((item) => item.id === accountDrawerId.value) ?? null;
});

function openAccountDrawer(inst: Instance): void {
  accountDrawerId.value = inst.id;
}

function closeAccountDrawer(): void {
  accountDrawerId.value = null;
}

const activePoolStats = computed(() => {
  let pools = 0;
  let totalAccounts = 0;
  for (const inst of instances.value) {
    if (!isAccountPoolInstance(inst)) {
      continue;
    }
    const count = accountPoolCount(inst);
    if (count > 0) {
      pools += 1;
    }
    totalAccounts += count;
  }
  return { pools, totalAccounts };
});

const breakerIssueCount = computed(
  () => instances.value.filter((inst) => inst.breaker?.open).length,
);

function instanceAutomationSummary(inst: Instance): string {
  const parts: string[] = [];
  if (inst.preset === 'workbuddy') {
    if (inst.workbuddy_auto_checkin) parts.push('每日自动签到已开启');
    if (inst.workbuddy_auto_travel) parts.push('自动猫猫旅行');
    const dt = inst.workbuddy_auth?.device_token;
    if (dt?.ready) {
      parts.push(dt.stale ? '风控令牌陈旧' : '风控令牌就绪');
    } else if (dt) {
      parts.push('风控令牌待配置');
    }
  } else if (inst.preset === 'minimax-code') {
    if (inst.minimax_code_auto_checkin) parts.push('每日自动签到已开启');
    if (inst.minimax_code_last_checkin_date) {
      parts.push(`上次签到 ${inst.minimax_code_last_checkin_date}`);
    }
  } else if (inst.preset === 'trae-cn') {
    if (inst.trae_auto_checkin) parts.push('每日自动签到已开启');
  } else if (inst.preset === 'loomy') {
    if (inst.loomy_auto_checkin) parts.push('每日自动签到已开启');
  } else if (inst.preset === 'atomcode') {
    if (inst.atomcode_auto_checkin) parts.push('每日自动领取套餐已开启');
  } else if (inst.preset === 'autoclaw-cn') {
    if (inst.autoclaw_auto_checkin) parts.push('每日自动签到已开启');
  }
  return parts.join(' · ');
}

function drawerSubtitle(inst: Instance): string {
  const parts: string[] = [];
  const count = accountPoolCount(inst);
  parts.push(count > 0 ? `${count} 个账号已连接` : '暂无已连接账号');
  const summary = instanceAutomationSummary(inst);
  if (summary) {
    parts.push(summary);
  }
  return parts.join(' · ');
}

/** 已配置管理页面的接入点：只有它能打开。 */
function canOpenMagpieWeb(inst: Instance): boolean {
  return inst.preset === 'magpie' && Boolean(inst.magpie_web?.url);
}

/** 管理页面在网关内的地址：同一来源，由网关代理并注入 Key。 */
function magpieWebSrc(inst: Instance): string {
  return `/admin/magpie/${inst.id}/`;
}

let quotaTimer: number | undefined;
let tickTimer: number | undefined;

/** 当前有哪些对外模型引用了这个接入点。信息来自 /models，不额外落库。 */
function usedBy(instanceName: string): string[] {
  return models.value
    .filter((m) => m.instances.some((c) => c.instance === instanceName))
    .map((m) => m.name);
}

/** 按接入点 id 索引额度报告。 */
const quotaByID = computed<Record<number, QuotaReport>>(() => {
  const map: Record<number, QuotaReport> = {};
  for (const report of quotaReports.value) {
    map[report.instance_id] = report;
  }
  return map;
});

/** 该接入点的额度窗口；没有额度接口的接入点返回空列表。 */
function quotaWindows(inst: Instance): QuotaWindow[] {
  const report = quotaByID.value[inst.id];
  if (!report?.supported) {
    return [];
  }
  return report.windows;
}

/** 该接入点的额度查询失败原因。 */
function quotaMessage(inst: Instance): string {
  const report = quotaByID.value[inst.id];
  if (!report?.supported) {
    return '';
  }
  return report.error ?? '';
}

/** 该接入点的积分余额；仅部分厂商（MiniMax Code）提供。 */
function quotaCredits(inst: Instance): QuotaCredits | undefined {
  const report = quotaByID.value[inst.id];
  if (!report?.supported) {
    return undefined;
  }
  return report.credits;
}

interface CardQuotaRow {
  key: string;
  label: string;
  pct: number;
  showBar: boolean;
  valueText: string;
  metaText: string;
}

/** 汇总账号池接入点在卡片上直接展示的额度/积分行（WorkBuddy / MiniMax Code / Loomy / AutoClaw）。 */
function cardAccountQuotas(inst: Instance): CardQuotaRow[] {
  const rows: CardQuotaRow[] = [];
  if (inst.preset === 'workbuddy') {
    const accounts = inst.workbuddy_auth?.accounts ?? [];
    for (const acct of accounts) {
      const c = acct.credits;
      if (!c) continue;
      const acctName = acct.nickname || acct.uid || '积分';
      const used = Math.max(0, c.total - c.remaining);
      const pct =
        c.unlimited || c.total <= 0 ? 0 : Math.min(100, Math.max(0, (used / c.total) * 100));
      rows.push({
        key: `wb:${acct.uid}`,
        label: accounts.length > 1 ? acctName : '积分',
        pct,
        showBar: !c.unlimited && c.total > 0,
        valueText: c.unlimited ? '积分无限' : `剩余 ${formatNumber(c.remaining)}`,
        metaText: c.unlimited
          ? c.plan || ''
          : `已用 ${formatNumber(used)}/${formatNumber(c.total)}${c.plan ? ` · ${c.plan}` : ''}`,
      });
    }
  } else if (inst.preset === 'minimax-code') {
    const accounts = inst.minimax_code_auth?.accounts ?? [];
    for (const acct of accounts) {
      const c = acct.credits;
      if (!c) continue;
      const acctName = acct.name || acct.email || acct.user_id || acct.id;
      rows.push({
        key: `mm:${acct.id}`,
        label: accounts.length > 1 ? acctName : '积分',
        pct: c.UsedPct,
        showBar: true,
        valueText: `余额 ${c.Balance}`,
        metaText: `已用 ${formatNumber(c.Used)}/${formatNumber(c.Total)}（${quotaPercent(c.UsedPct)}）`,
      });
    }
  } else if (inst.preset === 'loomy') {
    const accounts = inst.loomy_auth?.accounts ?? [];
    for (const acct of accounts) {
      const pts = acct.points;
      if (!pts) continue;
      const label = accounts.length > 1 ? acct.phone_mask || acct.uid : '积分';
      const dailyRem = pts.has_daily ? Math.max(0, pts.daily_remaining) : 0;
      const dailyLimit =
        pts.has_daily && pts.has_daily_limit && pts.daily_limit ? pts.daily_limit : 0;
      const dailySpent = dailyLimit > 0 ? Math.max(0, dailyLimit - dailyRem) : 0;
      const pct = dailyLimit > 0 ? Math.min(100, Math.max(0, (dailySpent / dailyLimit) * 100)) : 0;
      const totalParts: string[] = [];
      if (pts.has_daily) {
        totalParts.push(
          dailyLimit > 0
            ? `每日 ${formatNumber(dailyRem)}/${formatNumber(dailyLimit)}`
            : `每日剩余 ${formatNumber(dailyRem)}`,
        );
      }
      if (pts.has_permanent) {
        totalParts.push(`永久 ${formatNumber(pts.permanent)}`);
      }
      rows.push({
        key: `loomy:${acct.uid}`,
        label,
        pct,
        showBar: dailyLimit > 0,
        valueText: totalParts[0] ?? '暂无余额',
        metaText: totalParts.length > 1 ? totalParts.slice(1).join(' · ') : '',
      });
    }
  } else if (inst.preset === 'autoclaw-cn') {
    const accounts = inst.autoclaw_auth?.accounts ?? [];
    for (const acct of accounts) {
      const w = acct.wallets;
      if (!w) continue;
      const acctName = acct.display_name || acct.phone_mask || acct.uid;
      const details: string[] = [];
      if (w.wallets?.length) {
        details.push(
          w.wallets
            .map((item) => `${item.name || item.scope || '钱包'} ${formatNumber(item.balance)}`)
            .join(' · '),
        );
      }
      if (w.expiring_at && w.expiring_amount && w.expiring_amount > 0) {
        details.push(`将过期 ${formatNumber(w.expiring_amount)}`);
      }
      rows.push({
        key: `autoclaw:${acct.uid}`,
        label: accounts.length > 1 ? acctName : '积分',
        pct: w.total_balance <= 0 ? 100 : 0,
        showBar: true,
        valueText: `余额 ${formatNumber(w.total_balance)}`,
        metaText: details.join(' · '),
      });
    }
  }
  return rows;
}

/** 进度条宽度，限制在 0 到 100 之间。 */
function quotaWidth(pct: number): string {
  const value = Math.min(Math.max(pct, 0), 100);
  return `${value}%`;
}

/** 进度条配色：七成以下正常，九成以上告急。 */
function quotaLevel(pct: number): string {
  if (pct >= 90) {
    return 'danger';
  }
  if (pct >= 70) {
    return 'warn';
  }
  return 'ok';
}

/** 已用百分比。 */
function quotaPercent(pct: number): string {
  return `${Math.round(pct)}%`;
}

/** 格式化积分/额度数值，最多保留 2 位小数并去掉末尾多余的 0。 */
function formatNumber(value: number | undefined): string {
  if (value === undefined || !Number.isFinite(value)) {
    return '0';
  }
  const rounded = Math.round(value * 100) / 100;
  return rounded === 0 ? '0' : String(rounded);
}

/** 距窗口重置还有多久；上游没给重置时间时显示短横线。 */
function quotaCountdown(resetsAt?: string): string {
  if (!resetsAt) {
    return '-';
  }
  const target = new Date(resetsAt).getTime();
  if (Number.isNaN(target)) {
    return '-';
  }
  const diff = target - now.value;
  if (diff <= 0) {
    return '即将重置';
  }
  const minutes = Math.floor(diff / 60_000);
  const days = Math.floor(minutes / 1440);
  const hours = Math.floor((minutes % 1440) / 60);
  if (days > 0) {
    return `${days} 天 ${hours} 小时`;
  }
  if (hours > 0) {
    return `${hours} 小时 ${minutes % 60} 分`;
  }
  return `${minutes % 60} 分`;
}

function presetLabel(p: InstancePreset): string {
  return p.variant_name ? `${p.family_name}（${p.variant_name}）` : p.family_name;
}

function findPreset(id: string): InstancePreset | null {
  return presets.value.find((p) => p.id === id) ?? null;
}

const selectedPreset = computed<InstancePreset | null>(() => {
  const form = editing.value;
  if (form?.mode !== 'builtin') {
    return null;
  }
  return findPreset(form.preset);
});

/** 该预设的地址由部署位置决定，控制台允许填写/覆盖端点。 */
const isSelfHostedPreset = computed<boolean>(() => selectedPreset.value?.self_hosted === true);

/** 该预设是 magpie 自托管网关：只有它能配置管理页面。 */
const isMagpiePreset = computed<boolean>(() => selectedPreset.value?.id === 'magpie');

/** 该预设是 WorkBuddy：API Key 可留空，创建后在卡片上完成浏览器登录。 */
const isWorkBuddyPreset = computed<boolean>(() => selectedPreset.value?.id === 'workbuddy');

/** 该预设是 MiniMax Code：支持每日签到与自动签到。 */
const isMiniMaxCodePreset = computed<boolean>(() => selectedPreset.value?.id === 'minimax-code');

/** 该预设是 Trae CN：使用浏览器 OAuth 回调登录，并支持每日自动签到。 */
const isTraePreset = computed<boolean>(() => selectedPreset.value?.id === 'trae-cn');

/** 该预设是 Loomy：API Key 可留空，创建后在卡片上通过短信登录维护账号池。 */
const isLoomyPreset = computed<boolean>(() => selectedPreset.value?.id === 'loomy');
/** 该预设是 AutoClaw 国内：API Key 可留空，创建后在卡片上通过短信或粘贴 Token 维护账号池。 */
const isAutoClawPreset = computed<boolean>(() => selectedPreset.value?.id === 'autoclaw-cn');

/** 该预设是 AtomCode：使用浏览器 OAuth 或导入 CLI auth.toml 维护账号池。 */
const isAtomCodePreset = computed<boolean>(() => selectedPreset.value?.id === 'atomcode');

/** 当前选中的内置预设是否为免 API Key 的账号池模式。 */
const isAccountPoolPreset = computed<boolean>(() =>
  isAccountPoolPresetId(selectedPreset.value?.id),
);

/** 当前账号池预设的认证方式说明。 */
const accountPoolAuthHint = computed<string>(() => {
  switch (selectedPreset.value?.id) {
    case 'trae-cn':
      return '无需填写 API Key，保存后在卡片「管理账号」中通过浏览器 OAuth 授权并自动续签。';
    case 'loomy':
      return '无需填写 API Key，保存后在卡片「管理账号」中通过短信登录维护多个 Loomy 账号。';
    case 'atomcode':
      return '无需填写 API Key，保存后在卡片「管理账号」中通过 AtomGit OAuth 授权维护账号池。';
    case 'autoclaw-cn':
      return '无需填写 API Key，保存后在卡片「管理账号」中通过短信登录或粘贴 Token 维护账号池。';
    case 'minimax-code':
      return '无需填写 API Key，保存后在卡片「管理账号」中使用官方设备授权登录并自动续期令牌。';
    default:
      return '无需填写 API Key，保存后点击卡片「管理账号」即可扫码或 OAuth 登录并自动续期。';
  }
});

/** 当前预设的每日自动签到开关文案与说明。 */
const presetCheckinMeta = computed<{ label: string; hint: string } | null>(() => {
  switch (selectedPreset.value?.id) {
    case 'workbuddy':
      return {
        label: '每日自动签到',
        hint: '后台每天为账号池中每个已登录的 WorkBuddy 账号自动完成一次签到。',
      };
    case 'minimax-code':
      return {
        label: '每日自动签到',
        hint: '后台每天使用 MiniMax Code 账号自动签到一次，已签当天则跳过。',
      };
    case 'trae-cn':
      return {
        label: '每日自动签到',
        hint: '后台每天使用 Trae CN 账号自动签到一次，已签或不可签则跳过。',
      };
    case 'loomy':
      return {
        label: '每日自动签到',
        hint: '后台每天使用已配置网页会话的 Loomy 账号自动签到一次（Asia/Shanghai）。',
      };
    case 'atomcode':
      return {
        label: '每日自动领取套餐',
        hint: '后台每天按 Max → Pro → Lite 级联为 AtomCode 账号幂等领取 CodingPlan。',
      };
    case 'autoclaw-cn':
      return {
        label: '每日自动签到',
        hint: '后台每天为 AutoClaw 国内账号领取连续签到卡片奖励（Asia/Shanghai）。',
      };
    default:
      return null;
  }
});

/** 统一的自动签到双向绑定。 */
const autoCheckinEnabled = computed<boolean>({
  get() {
    const f = editing.value;
    if (!f) {
      return false;
    }
    switch (selectedPreset.value?.id) {
      case 'workbuddy':
        return f.workBuddyAutoCheckin;
      case 'minimax-code':
        return f.miniMaxCodeAutoCheckin;
      case 'trae-cn':
        return f.traeAutoCheckin;
      case 'loomy':
        return f.loomyAutoCheckin;
      case 'atomcode':
        return f.atomCodeAutoCheckin;
      case 'autoclaw-cn':
        return f.autoClawAutoCheckin;
      default:
        return false;
    }
  },
  set(val: boolean) {
    const f = editing.value;
    if (!f) {
      return;
    }
    switch (selectedPreset.value?.id) {
      case 'workbuddy':
        f.workBuddyAutoCheckin = val;
        break;
      case 'minimax-code':
        f.miniMaxCodeAutoCheckin = val;
        break;
      case 'trae-cn':
        f.traeAutoCheckin = val;
        break;
      case 'loomy':
        f.loomyAutoCheckin = val;
        break;
      case 'atomcode':
        f.atomCodeAutoCheckin = val;
        break;
      case 'autoclaw-cn':
        f.autoClawAutoCheckin = val;
        break;
      default:
        break;
    }
  },
});

/** 内置模式下只读展示的端点：优先取预设自带的地址。 */
const builtinEndpoints = computed<InstanceEndpoint[]>(() => {
  const form = editing.value;
  if (form?.mode !== 'builtin') {
    return [];
  }
  const preset = selectedPreset.value;
  if (!preset || preset.self_hosted) {
    return [];
  }
  const list: InstanceEndpoint[] = [];
  if (preset.openai_base_url) {
    list.push({ protocol: 'openai', base_url: preset.openai_base_url });
  }
  if (preset.anthropic_base_url) {
    list.push({ protocol: 'anthropic', base_url: preset.anthropic_base_url });
  }
  return list;
});

/** 当前已填写的模型数量。 */
const declaredModelCount = computed(() =>
  editing.value ? modelLines(editing.value.modelsText).length : 0,
);

/** WorkBuddy 模型列表（官方倍率 + 当前已声明的未知模型），按倍率升序。 */
const workBuddyModelRows = computed<{ model: string; multiplier: string }[]>(() => {
  if (selectedPreset.value?.id !== 'workbuddy') {
    return [];
  }
  const multipliers = selectedPreset.value.model_multipliers ?? {};
  const rows = Object.entries(multipliers)
    .map(([model, multiplier]) => ({ model, multiplier }))
    .sort((a, b) => {
      const diff = Number(a.multiplier) - Number(b.multiplier);
      return diff !== 0 ? diff : a.model.localeCompare(b.model);
    });
  const known = new Set(rows.map((row) => row.model));
  const form = editing.value;
  if (form) {
    for (const line of modelLines(form.modelsText)) {
      const model = modelLineUpstream(line);
      if (model && !known.has(model)) {
        known.add(model);
        rows.push({ model, multiplier: '' });
      }
    }
  }
  return rows;
});

/** 按搜索关键字过滤后的候选模型列表。 */
const filteredCandidates = computed(() => {
  const q = candidateSearch.value.trim().toLowerCase();
  if (!q) {
    return candidates.value;
  }
  return candidates.value.filter((c) => c.id.toLowerCase().includes(q));
});

/** 高级容错与代理设置中非默认配置项数量，用于折叠区摘要提示。 */
const advancedCustomCount = computed(() => {
  const f = editing.value;
  if (!f) {
    return 0;
  }
  let count = 0;
  if (f.maxFails.trim() !== '' && f.maxFails.trim() !== '3' && f.maxFails.trim() !== '0') {
    count += 1;
  }
  if (
    f.cooldownSecs.trim() !== '' &&
    f.cooldownSecs.trim() !== '30' &&
    f.cooldownSecs.trim() !== '0'
  ) {
    count += 1;
  }
  if (f.timeoutSecs.trim() !== '' && f.timeoutSecs.trim() !== '0') {
    count += 1;
  }
  if (f.mode === 'custom' && f.sessionHeader.trim() !== '') {
    count += 1;
  }
  if (f.failoverStatuses.trim() !== '') {
    count += 1;
  }
  if (f.proxyUrl.trim() !== '' || (f.proxyHasAuth && !f.clearProxy)) {
    count += 1;
  }
  return count;
});

/** 预设编译进来的默认端点，用于预填自托管预设的可编辑地址。 */
function presetDefaultEndpoints(preset: InstancePreset): EndpointRow[] {
  const rows: EndpointRow[] = [];
  if (preset.openai_base_url) {
    rows.push({ protocol: 'openai', base_url: preset.openai_base_url });
  }
  if (preset.anthropic_base_url) {
    rows.push({ protocol: 'anthropic', base_url: preset.anthropic_base_url });
  }
  return rows;
}

/** 新建表单的初始端点：只有自托管预设才把默认地址带进可编辑表单。 */
function initialEndpoints(preset: InstancePreset | undefined): EndpointRow[] {
  if (preset?.self_hosted) {
    const rows = presetDefaultEndpoints(preset);
    if (rows.length) {
      return rows;
    }
  }
  return [{ protocol: 'openai', base_url: '' }];
}

function newForm(): InstanceForm {
  const first = presets.value[0];
  return {
    id: null,
    mode: presets.value.length ? 'builtin' : 'custom',
    name: first ? first.default_name : '',
    preset: first ? first.id : '',
    apiKey: '',
    keyHint: '',
    endpoints: initialEndpoints(first),
    modelsText: first ? first.models.join('\n') : '',
    allowPrivateUpstream: first?.self_hosted === true && first.private_upstream === true,
    sessionHeader: '',
    failoverStatuses: '',
    proxyUrl: '',
    proxyUrlHint: '',
    proxyHasAuth: false,
    clearProxy: false,
    magpieWebUrl: '',
    magpieWebKey: '',
    magpieWebKeyHint: '',
    magpieWebStoredUrl: '',
    workBuddyAutoCheckin: false,
    workBuddyAutoTravel: false,
    miniMaxCodeAutoCheckin: false,
    traeAutoCheckin: false,
    loomyAutoCheckin: false,
    atomCodeAutoCheckin: false,
    autoClawAutoCheckin: false,
    maxFails: '3',
    cooldownSecs: '30',
    timeoutSecs: '0',
  };
}

function applyPreset(form: InstanceForm, id: string, overwriteModels: boolean) {
  const prevPreset = findPreset(form.preset);
  form.preset = id;
  const preset = findPreset(id);
  if (!preset) {
    return;
  }
  if (!form.name.trim() || form.name.trim() === prevPreset?.default_name) {
    form.name = preset.default_name;
  }
  if (form.mode === 'builtin') {
    if (preset.self_hosted) {
      // 自托管预设的地址取决于部署位置，预填默认值后允许修改。
      form.endpoints = initialEndpoints(preset);
      form.allowPrivateUpstream = preset.private_upstream === true;
    } else {
      form.allowPrivateUpstream = false;
    }
  }
  if (overwriteModels || !form.modelsText.trim()) {
    form.modelsText = preset.models.join('\n');
  }
}

function choosePreset(id: string) {
  const form = editing.value;
  if (form?.id !== null) {
    return;
  }
  resetCandidates();
  applyPreset(form, id, true);
}

function setMode(mode: InstanceMode) {
  const form = editing.value;
  if (!form) {
    return;
  }
  form.mode = mode;
  resetCandidates();
  if (mode === 'builtin') {
    applyPreset(form, form.preset || presets.value[0]?.id || '', true);
    // 自托管预设通常在本机/内网，默认放行；其余内置预设是公网厂商地址，
    // 放行内网对它没有意义，顺手清掉，免得留下一个看不见的开关。
    const preset = findPreset(form.preset);
    form.allowPrivateUpstream = preset?.self_hosted === true && preset.private_upstream === true;
  }
}

function addEndpoint(form: InstanceForm) {
  // 目前只有 openai / anthropic 两种协议，每种仅能配置一个地址。
  if (form.endpoints.length >= 2) {
    return;
  }
  const used = new Set(form.endpoints.map((ep) => ep.protocol));
  const nextProtocol: InstanceEndpoint['protocol'] = used.has('openai') ? 'anthropic' : 'openai';
  form.endpoints.push({ protocol: nextProtocol, base_url: '' });
}

function removeEndpoint(form: InstanceForm, index: number) {
  if (form.endpoints.length <= 1) {
    return;
  }
  form.endpoints.splice(index, 1);
}

/** 把多行文本切成非空的模型名列表。 */
function modelLines(text: string): string[] {
  return text
    .split('\n')
    .map((line) => line.trim())
    .filter(Boolean);
}

function modelLineUpstream(line: string): string {
  const idx = line.indexOf('=');
  return (idx >= 0 ? line.slice(idx + 1) : line).trim();
}

function isDeclaredWorkBuddyModel(model: string): boolean {
  const form = editing.value;
  if (!form) {
    return false;
  }
  return modelLines(form.modelsText).some((line) => modelLineUpstream(line) === model);
}

function toggleWorkBuddyModel(model: string): void {
  const form = editing.value;
  if (!form) {
    return;
  }
  const lines = modelLines(form.modelsText);
  const remaining = lines.filter((line) => modelLineUpstream(line) !== model);
  if (remaining.length === lines.length) {
    remaining.push(model);
  }
  form.modelsText = remaining.join('\n');
}

/** 清空上一次查询留下的候选模型。 */
function resetCandidates() {
  candidates.value = [];
  candidateSearch.value = '';
  candidatesLoading.value = false;
  candidatesWarning.value = '';
  candidatesError.value = '';
}

/** 查询内置端点上游的模型列表，作为待选建议。 */
async function queryCandidates() {
  const form = editing.value;
  if (form?.mode !== 'builtin') {
    return;
  }
  const preset = selectedPreset.value;
  if (!preset) {
    return;
  }

  const apiKey = form.apiKey.trim();
  // 编辑已保存的接入点时可以留空：后端会复用已存储的 Key、端点与代理。
  const reuseStored = form.id !== null && !apiKey;
  if (
    form.id === null &&
    !apiKey &&
    !isWorkBuddyPreset.value &&
    !isTraePreset.value &&
    !isLoomyPreset.value &&
    !isAtomCodePreset.value &&
    !isAutoClawPreset.value
  ) {
    candidatesError.value = '请先填写上游 API Key';
    return;
  }

  candidatesLoading.value = true;
  candidatesWarning.value = '';
  candidatesError.value = '';
  try {
    const reqBody: {
      instance_id?: number;
      preset: string;
      api_key?: string;
      proxy_url?: string;
      endpoints?: InstanceEndpoint[];
      allow_private_upstream?: boolean;
    } = {
      preset: form.preset,
    };
    if (form.id !== null) {
      reqBody.instance_id = form.id;
    }
    if (apiKey) {
      reqBody.api_key = apiKey;
    }
    if (!reuseStored) {
      if (preset.self_hosted) {
        const endpoints = collectEndpoints(form);
        if (!endpoints) {
          candidatesError.value = error.value || '请先填写合法的端点地址';
          return;
        }
        reqBody.endpoints = endpoints;
        reqBody.allow_private_upstream = form.allowPrivateUpstream;
      }
      const proxyUrl = form.proxyUrl.trim();
      if (proxyUrl) {
        reqBody.proxy_url = proxyUrl;
      }
    }
    const result = await api<PresetModelCandidates>('/preset-models', {
      method: 'POST',
      body: JSON.stringify(reqBody),
    });
    candidates.value = result.models;
    candidateSearch.value = '';
    candidatesWarning.value = result.warning ?? '';
    if (!result.models.length && !result.warning) {
      candidatesError.value = '上游没有返回可用的聊天模型';
    }
  } catch (e) {
    candidates.value = [];
    candidatesError.value = errorMessage(e);
  } finally {
    candidatesLoading.value = false;
  }
}

/** 判断一个候选是否已经写进模型文本框。 */
function candidateAdded(id: string): boolean {
  const form = editing.value;
  if (!form) {
    return false;
  }
  return modelLines(form.modelsText).includes(id);
}

/** 点击候选时在模型文本框里添加或移除该模型。 */
function toggleCandidate(id: string) {
  const form = editing.value;
  if (!form) {
    return;
  }
  const current = modelLines(form.modelsText);
  const next = current.includes(id) ? current.filter((name) => name !== id) : [...current, id];
  form.modelsText = next.join('\n');
}

/** 把当前筛选结果里尚未添加的模型一次性写入文本框。 */
function addAllCandidates() {
  const form = editing.value;
  if (!form) {
    return;
  }
  const next = modelLines(form.modelsText);
  const seen = new Set(next);
  for (const candidate of filteredCandidates.value) {
    if (seen.has(candidate.id)) {
      continue;
    }
    seen.add(candidate.id);
    next.push(candidate.id);
  }
  form.modelsText = next.join('\n');
}

/** 解析表单里的非负整数，非法时返回 null。 */
function parseCount(raw: string): number | null {
  const text = raw.trim();
  if (text === '') {
    return null;
  }
  const value = Number(text);
  if (!Number.isInteger(value) || value < 0) {
    return null;
  }
  return value;
}

/**
 * 解析「额外可切换状态码」。空输入返回空数组（合法）；
 * 出现 400-599 之外的整数时返回 null，由调用方提示错误。
 */
function parseStatusCodes(raw: string): number[] | null {
  const out: number[] = [];
  for (const part of raw.split(/[,，\s]+/)) {
    const text = part.trim();
    if (!text) {
      continue;
    }
    const value = Number(text);
    if (!Number.isInteger(value) || value < 400 || value > 599) {
      return null;
    }
    if (!out.includes(value)) {
      out.push(value);
    }
  }
  return out.sort((a, b) => a - b);
}

/** 收集自定义模式下的端点列表，非法时写好错误信息并返回 null。 */
function collectEndpoints(form: InstanceForm): InstanceEndpoint[] | null {
  const list: InstanceEndpoint[] = [];
  const seen = new Set<string>();
  for (const row of form.endpoints) {
    const base = row.base_url.trim();
    if (!base) {
      error.value = '请填写每个端点的 base URL，或删掉多余的行';
      return null;
    }
    if (seen.has(row.protocol)) {
      error.value = `协议 ${row.protocol} 重复了，同一个接入点每种协议只能有一个地址`;
      return null;
    }
    seen.add(row.protocol);
    list.push({ protocol: row.protocol, base_url: base });
  }
  if (!list.length) {
    error.value = '至少需要一个端点';
    return null;
  }
  return list;
}

async function loadPresets() {
  try {
    presets.value = await api<InstancePreset[]>('/provider-presets');
  } catch {
    presets.value = [];
  }
}

/** 拉取各接入点的套餐额度。额度查询失败不影响接入点列表。 */
async function loadQuota() {
  try {
    const res = await api<QuotaReports>('/quota');
    quotaReports.value = res.reports ?? [];
    quotaError.value = '';
  } catch (e) {
    quotaError.value = errorMessage(e);
  }
}

async function load() {
  loading.value = true;
  error.value = '';
  try {
    const [instanceList, modelList] = await Promise.all([
      api<Instance[]>('/instances'),
      api<Model[]>('/models'),
    ]);
    instances.value = instanceList;
    models.value = modelList;
    for (const inst of instanceList) {
      if (inst.workbuddy_auth?.status === 'pending') {
        scheduleWorkBuddyPoll(inst.id);
      }
      if (inst.trae_auth?.status === 'pending') {
        scheduleTraePoll(inst.id);
      }
      if (inst.minimax_code_auth?.status === 'pending') {
        scheduleMiniMaxCodePoll(inst.id);
      }
    }
  } catch (e) {
    error.value = errorMessage(e);
  } finally {
    loading.value = false;
  }
}

function openCreate() {
  error.value = '';
  showApiKey.value = false;
  resetCandidates();
  editing.value = newForm();
}

function openEdit(inst: Instance) {
  error.value = '';
  showApiKey.value = false;
  resetCandidates();
  editing.value = {
    id: inst.id,
    mode: inst.source === 'builtin' ? 'builtin' : 'custom',
    name: inst.name,
    preset: inst.preset ?? '',
    apiKey: '',
    keyHint: inst.key_hint,
    endpoints: inst.endpoints.map((ep) => ({
      protocol: ep.protocol,
      base_url: ep.base_url,
    })),
    modelsText: inst.models.join('\n'),
    allowPrivateUpstream: inst.allow_private_upstream,
    sessionHeader: inst.session_header ?? '',
    failoverStatuses: inst.failover_statuses.join(', '),
    proxyUrl: inst.proxy_has_auth ? '' : (inst.proxy_url ?? ''),
    proxyUrlHint: inst.proxy_url ?? '',
    proxyHasAuth: Boolean(inst.proxy_has_auth),
    clearProxy: false,
    magpieWebUrl: inst.magpie_web?.url ?? '',
    magpieWebKey: '',
    magpieWebKeyHint: inst.magpie_web?.key_hint ?? '',
    magpieWebStoredUrl: inst.magpie_web?.url ?? '',
    workBuddyAutoCheckin: inst.workbuddy_auto_checkin,
    workBuddyAutoTravel: inst.workbuddy_auto_travel,
    miniMaxCodeAutoCheckin: inst.minimax_code_auto_checkin,
    traeAutoCheckin: inst.trae_auto_checkin,
    loomyAutoCheckin: inst.loomy_auto_checkin,
    atomCodeAutoCheckin: inst.atomcode_auto_checkin,
    autoClawAutoCheckin: inst.autoclaw_auto_checkin,
    maxFails: String(inst.max_fails),
    cooldownSecs: String(inst.cooldown_secs),
    timeoutSecs: String(inst.timeout_secs),
  };
}

function closeModal() {
  editing.value = null;
  draftTestResult.value = null;
  draftTestError.value = '';
  resetCandidates();
}

function testStatusLabel(status: EndpointTestStatus): string {
  switch (status) {
    case 'ok':
      return '正常';
    case 'reachable':
      return '可达';
    case 'auth_error':
      return '鉴权失败';
    case 'error':
      return '失败';
  }
}

function testStatusClass(status: EndpointTestStatus): string {
  switch (status) {
    case 'ok':
      return 'ok';
    case 'reachable':
      return 'accent';
    case 'auth_error':
    case 'error':
      return 'danger';
  }
}

function omitKey<T>(record: Record<number, T>, id: number): Record<number, T> {
  const key = String(id);
  const out: Record<number, T> = {};
  for (const [k, v] of Object.entries(record)) {
    if (k !== key) {
      out[Number(k)] = v;
    }
  }
  return out;
}

function clearCardTest(id: number) {
  testResults.value = omitKey(testResults.value, id);
  testErrors.value = omitKey(testErrors.value, id);
  modelTestResults.value = omitKey(modelTestResults.value, id);
}

function modelTestKey(id: number, model: string): string {
  return `${id}:${model}`;
}

function instanceModelTestList(id: number): ModelTestResponse[] {
  const map = modelTestResults.value[id];
  return map ? Object.values(map) : [];
}

/** 点击卡片上的模型标签进行单模型连通性测试。 */
async function testModel(inst: Instance, model: string) {
  const key = modelTestKey(inst.id, model);
  if (modelTestingKeys.value[key]) {
    return;
  }
  modelTestingKeys.value = { ...modelTestingKeys.value, [key]: true };
  try {
    const res = await api<ModelTestResponse>(`/instances/${inst.id}/test-model`, {
      method: 'POST',
      body: JSON.stringify({ model }),
    });
    const prev = modelTestResults.value[inst.id] ?? {};
    modelTestResults.value = {
      ...modelTestResults.value,
      [inst.id]: { ...prev, [model]: res },
    };
  } catch (e) {
    const prev = modelTestResults.value[inst.id] ?? {};
    modelTestResults.value = {
      ...modelTestResults.value,
      [inst.id]: {
        ...prev,
        [model]: {
          model,
          protocol: inst.endpoints[0]?.protocol ?? 'openai',
          ok: false,
          status: 'error',
          latency_ms: 0,
          message: errorMessage(e),
        },
      },
    };
  } finally {
    const next: Record<string, boolean> = {};
    for (const [k, v] of Object.entries(modelTestingKeys.value)) {
      if (k !== key) {
        next[k] = v;
      }
    }
    modelTestingKeys.value = next;
  }
}

/** 测试已保存的接入点。 */
async function testInstance(inst: Instance) {
  testingIds.value = { ...testingIds.value, [inst.id]: true };
  clearCardTest(inst.id);
  try {
    const res = await api<InstanceTestResponse>(`/instances/${inst.id}/test`, {
      method: 'POST',
    });
    testResults.value = { ...testResults.value, [inst.id]: res };
  } catch (e) {
    testErrors.value = { ...testErrors.value, [inst.id]: errorMessage(e) };
  } finally {
    testingIds.value = omitKey(testingIds.value, inst.id);
  }
}

/** 在弹窗保存前测试当前表单草稿。 */
async function testDraft() {
  const f = editing.value;
  if (!f) {
    return;
  }
  draftTestError.value = '';
  draftTestResult.value = null;

  const payload: InstanceTestPayload = {
    allow_private_upstream: f.allowPrivateUpstream,
  };
  if (f.id !== null) {
    payload.instance_id = f.id;
  }
  if (f.mode === 'builtin') {
    payload.preset = f.preset;
    if (selectedPreset.value?.self_hosted) {
      const endpoints = collectEndpoints(f);
      if (!endpoints) {
        draftTestError.value = error.value || '请先填写合法的端点地址';
        return;
      }
      payload.endpoints = endpoints;
    }
  } else {
    const endpoints = collectEndpoints(f);
    if (!endpoints) {
      draftTestError.value = error.value || '请先填写合法的端点地址';
      return;
    }
    payload.endpoints = endpoints;
  }
  const needsApiKey =
    !isWorkBuddyPreset.value &&
    !isMiniMaxCodePreset.value &&
    !isTraePreset.value &&
    !isLoomyPreset.value &&
    !isAtomCodePreset.value &&
    !isAutoClawPreset.value;
  if (f.apiKey.trim()) {
    payload.api_key = f.apiKey.trim();
  } else if (f.id === null && needsApiKey) {
    draftTestError.value = '请先填写上游 API Key';
    return;
  }
  if (f.proxyHasAuth) {
    if (f.clearProxy) {
      payload.proxy_url = '';
    } else if (f.proxyUrl.trim()) {
      payload.proxy_url = f.proxyUrl.trim();
    }
  } else {
    payload.proxy_url = f.proxyUrl.trim();
  }

  draftTesting.value = true;
  try {
    draftTestResult.value = await api<InstanceTestResponse>('/instances/test', {
      method: 'POST',
      body: JSON.stringify(payload),
    });
  } catch (e) {
    draftTestError.value = errorMessage(e);
  } finally {
    draftTesting.value = false;
  }
}

async function save() {
  const f = editing.value;
  if (!f) {
    return;
  }

  const name = f.name.trim();
  if (!name) {
    error.value = '请填写接入点名称';
    return;
  }
  if (f.id === null && !f.apiKey.trim() && !isAccountPoolPreset.value) {
    error.value = '请填写上游 API Key';
    return;
  }

  const supported = modelLines(f.modelsText);
  if (!supported.length) {
    error.value = '请填写该接入点支持的上游模型名（每行一个）';
    return;
  }

  const maxFails = parseCount(f.maxFails);
  const cooldownSecs = parseCount(f.cooldownSecs);
  const timeoutSecs = parseCount(f.timeoutSecs);
  if (maxFails === null || cooldownSecs === null || timeoutSecs === null) {
    error.value = '熔断阈值、冷却时间与超时都必须是 0 或正整数';
    return;
  }
  const failoverStatuses = parseStatusCodes(f.failoverStatuses);
  if (failoverStatuses === null) {
    error.value = '额外可切换状态码必须是 400-599 的整数，用逗号分隔';
    return;
  }

  const payload: InstancePayload = { name, models: supported };
  if (f.mode === 'builtin') {
    // preset 一旦创建不可更改：编辑已有接入点时不提交该字段。
    if (f.id === null) {
      payload.preset = f.preset;
    }
    // 自托管预设的地址由操作者填写，即使走内置模式也要提交。
    if (selectedPreset.value?.self_hosted) {
      const endpoints = collectEndpoints(f);
      if (!endpoints) {
        return;
      }
      payload.endpoints = endpoints;
    }
  } else {
    const endpoints = collectEndpoints(f);
    if (!endpoints) {
      return;
    }
    payload.endpoints = endpoints;
  }
  if (!isAccountPoolPreset.value && (f.id === null || f.apiKey.trim())) {
    payload.api_key = f.apiKey.trim();
  }
  if (isWorkBuddyPreset.value) {
    payload.workbuddy_auto_checkin = f.workBuddyAutoCheckin;
    payload.workbuddy_auto_travel = f.workBuddyAutoTravel;
  }
  if (isMiniMaxCodePreset.value) {
    payload.minimax_code_auto_checkin = f.miniMaxCodeAutoCheckin;
  }
  if (isTraePreset.value) {
    payload.trae_auto_checkin = f.traeAutoCheckin;
  }
  if (isLoomyPreset.value) {
    payload.loomy_auto_checkin = f.loomyAutoCheckin;
  }
  if (isAtomCodePreset.value) {
    payload.atomcode_auto_checkin = f.atomCodeAutoCheckin;
  }
  if (isAutoClawPreset.value) {
    payload.autoclaw_auto_checkin = f.autoClawAutoCheckin;
  }

  payload.max_fails = maxFails;
  payload.cooldown_secs = cooldownSecs;
  payload.timeout_secs = timeoutSecs;
  payload.allow_private_upstream = f.allowPrivateUpstream;
  payload.failover_statuses = failoverStatuses;
  payload.session_header = f.sessionHeader.trim();
  if (f.proxyHasAuth) {
    if (f.clearProxy) {
      payload.proxy_url = '';
    } else if (f.proxyUrl.trim()) {
      payload.proxy_url = f.proxyUrl.trim();
    }
  } else {
    payload.proxy_url = f.proxyUrl.trim();
  }

  // magpie 管理页面：只有 magpie 预设才有；编辑时 Key 留空表示沿用已保存的 Key。
  if (isMagpiePreset.value) {
    const webUrl = f.magpieWebUrl.trim();
    const webKey = f.magpieWebKey.trim();
    if (!webUrl) {
      if (f.magpieWebKeyHint) {
        // 原来配置过，现在地址被清空：整组清除。
        payload.magpie_web = { url: '', key: '' };
      }
    } else if (webKey) {
      payload.magpie_web = { url: webUrl, key: webKey };
    } else if (f.id === null || !f.magpieWebKeyHint || webUrl !== f.magpieWebStoredUrl) {
      error.value = '请填写 magpie 管理页面的 Key（修改地址后需要重新填写）';
      return;
    }
    // 地址未变且 Key 留空：不提交该字段，后端保留原配置。
  }

  saving.value = true;
  error.value = '';
  const isCreate = f.id === null;
  try {
    if (isCreate) {
      await api<Instance>('/instances', { method: 'POST', body: JSON.stringify(payload) });
    } else {
      await api<Instance>(`/instances/${f.id}`, {
        method: 'PUT',
        body: JSON.stringify(payload),
      });
    }
    closeModal();
    await load();
    void loadQuota();
    showToast(isCreate ? `已新增接入点「${name}」` : `已保存接入点「${name}」`);
  } catch (e) {
    error.value = errorMessage(e);
  } finally {
    saving.value = false;
  }
}

async function remove(inst: Instance) {
  const refs = usedBy(inst.name);
  const used = refs.length ? `它仍被模型 ${refs.join('、')} 引用，需要先从这些模型里移除。` : '';
  if (!confirmAction(`删除上游接入点「${inst.name}」？${used}`)) {
    return;
  }
  error.value = '';
  try {
    await api<null>(`/instances/${inst.id}`, { method: 'DELETE' });
    await load();
    showToast(`已删除接入点「${inst.name}」`);
  } catch (e) {
    error.value = errorMessage(e);
  }
}

/** 手动重置接入点的熔断冷却状态。 */
async function resetBreaker(inst: Instance) {
  error.value = '';
  try {
    await api<Instance>(`/instances/${inst.id}/reset-breaker`, { method: 'POST' });
    await load();
    showToast(`已重置「${inst.name}」的熔断状态`);
  } catch (e) {
    error.value = errorMessage(e);
  }
}

function isWorkBuddyInstance(inst: Instance): boolean {
  return inst.preset === 'workbuddy';
}

function isLoomyInstance(inst: Instance): boolean {
  return inst.preset === 'loomy';
}

function isAtomCodeInstance(inst: Instance): boolean {
  return inst.preset === 'atomcode';
}

function onAtomCodeUpdated(instanceId: number, auth: AtomCodeAuthView): void {
  const inst = instances.value.find((i) => i.id === instanceId);
  if (inst) {
    inst.atomcode_auth = auth;
  }
}

function onLoomyUpdated(instanceId: number, auth: LoomyAuthView): void {
  const inst = instances.value.find((item) => item.id === instanceId);
  if (inst) {
    inst.loomy_auth = auth;
  }
}

function isAutoClawInstance(inst: Instance): boolean {
  return inst.preset === 'autoclaw-cn';
}

function onAutoClawUpdated(instanceId: number, auth: AutoClawAuthView): void {
  const inst = instances.value.find((item) => item.id === instanceId);
  if (inst) {
    inst.autoclaw_auth = auth;
  }
}

function isMiniMaxCodeInstance(inst: Instance): boolean {
  return inst.preset === 'minimax-code';
}

function isTraeInstance(inst: Instance): boolean {
  return inst.preset === 'trae-cn';
}

function stopTraePoll(id: number): void {
  const timer = traePollTimers.get(id);
  if (timer !== undefined) {
    window.clearTimeout(timer);
    traePollTimers.delete(id);
  }
}

function scheduleTraePoll(id: number): void {
  stopTraePoll(id);
  const timer = window.setTimeout(() => {
    void pollTraeStatus(id);
  }, 1500);
  traePollTimers.set(id, timer);
}

async function pollTraeStatus(id: number): Promise<void> {
  try {
    const view = await api<Instance['trae_auth']>(`/instances/${id}/trae/auth`);
    const inst = instances.value.find((item) => item.id === id);
    if (inst && view) {
      inst.trae_auth = view;
    }
    if (view?.status === 'pending') {
      scheduleTraePoll(id);
      return;
    }
    await load();
  } catch {
    stopTraePoll(id);
  }
}

function traeStatusLabel(status?: string, count?: number): string {
  if (status === 'pending') return '等待授权';
  if (status === 'expired') return '已过期';
  if (status === 'error') return '异常';
  if (status === 'signed_in' || (count ?? 0) > 0) return `已连接 ${count ?? 0} 个账号`;
  return '未登录';
}

function traeStatusClass(status?: string, count?: number): string {
  if (status === 'pending') return 'warn';
  if (status === 'expired' || status === 'error') return 'danger';
  if (status === 'signed_in' || (count ?? 0) > 0) return 'ok';
  return 'off';
}

function formatTraeExpiry(unix?: number): string {
  if (!unix || unix <= 0) return '';
  return new Date(unix * 1000).toLocaleString();
}

function traeAccountKey(acct: { uid?: string; device_id?: string }): string {
  return acct.uid || acct.device_id || '';
}

async function loginTrae(inst: Instance) {
  error.value = '';
  traeLoggingIn.value[inst.id] = true;
  try {
    const res = await api<{ status: string; auth_url?: string }>(
      `/instances/${inst.id}/trae/login`,
      { method: 'POST' },
    );
    if (res.auth_url) {
      window.open(res.auth_url, '_blank', 'noopener,noreferrer');
      showToast('已打开 Trae CN 登录页面，授权后将加入账号池');
    } else {
      showToast('已发起 Trae CN 登录');
    }
    await load();
    scheduleTraePoll(inst.id);
  } catch (e) {
    error.value = errorMessage(e);
  } finally {
    traeLoggingIn.value[inst.id] = false;
  }
}

async function submitTraeCallback(inst: Instance) {
  const raw = (traeCallbackURLs.value[inst.id] ?? '').trim();
  if (!raw) return;
  error.value = '';
  traeSubmittingCallback.value[inst.id] = true;
  try {
    await api<Instance['trae_auth']>(`/instances/${inst.id}/trae/callback`, {
      method: 'POST',
      body: JSON.stringify({ callback_url: raw }),
    });
    traeCallbackURLs.value[inst.id] = '';
    stopTraePoll(inst.id);
    showToast('Trae CN 账号已加入账号池');
    await load();
  } catch (e) {
    error.value = errorMessage(e);
  } finally {
    traeSubmittingCallback.value[inst.id] = false;
  }
}

async function checkinTrae(inst: Instance, accountKey?: string) {
  error.value = '';
  traeChecking.value[inst.id] = true;
  try {
    const res = await api<{
      outcome?: string;
      credit?: number;
      message?: string;
      results?: { outcome: string; credit?: number; message?: string }[];
    }>(`/instances/${inst.id}/trae/checkin`, {
      method: 'POST',
      body: JSON.stringify(accountKey ? { uid: accountKey } : {}),
    });
    await load();
    if (res.results && res.results.length > 0) {
      const claimed = res.results.filter((r) => r.outcome === 'claimed').length;
      const done = res.results.filter((r) => r.outcome === 'done').length;
      showToast(`Trae CN 签到完成：新增 ${claimed}，已签 ${done}，共 ${res.results.length} 个账号`);
    } else if (res.outcome === 'claimed') {
      showToast(`Trae CN 签到成功，获得 ${res.credit ?? 0} 积分`);
    } else if (res.outcome === 'done') {
      showToast('Trae CN 今日已签到');
    } else {
      showToast(res.message || 'Trae CN 今日暂不可签到');
    }
  } catch (e) {
    error.value = errorMessage(e);
  } finally {
    traeChecking.value[inst.id] = false;
  }
}

async function refreshTraeAccount(inst: Instance, accountKey: string) {
  error.value = '';
  try {
    await api(`/instances/${inst.id}/trae/refresh`, {
      method: 'POST',
      body: JSON.stringify({ uid: accountKey }),
    });
    showToast('已刷新 Trae CN 账号令牌');
    await load();
  } catch (e) {
    error.value = errorMessage(e);
  }
}

async function removeTraeAccount(inst: Instance, accountKey: string, label: string) {
  if (!confirmAction(`确定从账号池中移除「${label}」吗？`)) return;
  error.value = '';
  try {
    await api(`/instances/${inst.id}/trae/accounts/remove`, {
      method: 'POST',
      body: JSON.stringify({ uid: accountKey }),
    });
    showToast('已移除账号');
    await load();
  } catch (e) {
    error.value = errorMessage(e);
  }
}

/** 手动触发 MiniMax Code 每日签到。 */
async function checkinMiniMaxCode(inst: Instance) {
  error.value = '';
  mmChecking.value[inst.id] = true;
  try {
    const res = await api<{ outcome: string; credit: number; streak: number; message?: string }>(
      `/instances/${inst.id}/minimax-code/checkin`,
      { method: 'POST' },
    );
    await load();
    if (res.outcome === 'claimed') {
      showToast(`MiniMax Code 签到成功，获得 ${res.credit} 积分`);
    } else if (res.outcome === 'done') {
      showToast('MiniMax Code 今日已签到');
    } else {
      showToast(res.message || 'MiniMax Code 今日暂不可签到');
    }
  } catch (e) {
    error.value = errorMessage(e);
  } finally {
    mmChecking.value[inst.id] = false;
  }
}

function patchMiniMaxCodeAuth(id: number, auth: MiniMaxCodeAuthView): void {
  const inst = instances.value.find((item) => item.id === id);
  if (inst) {
    inst.minimax_code_auth = auth;
  }
}

function mmStatusLabel(status?: MiniMaxCodeAuthView['status']): string {
  switch (status) {
    case 'logged_in':
      return '已登录';
    case 'pending':
      return '等待授权';
    case 'expired':
      return '已过期';
    default:
      return '未登录';
  }
}

function mmStatusClass(status?: MiniMaxCodeAuthView['status']): string {
  switch (status) {
    case 'logged_in':
      return 'ok';
    case 'pending':
      return 'warn';
    case 'expired':
      return 'danger';
    default:
      return 'off';
  }
}

function stopMiniMaxCodePoll(id: number): void {
  const timer = mmPollTimers.get(id);
  if (timer !== undefined) {
    window.clearTimeout(timer);
    mmPollTimers.delete(id);
  }
}

function scheduleMiniMaxCodePoll(id: number): void {
  stopMiniMaxCodePoll(id);
  const timer = window.setTimeout(async () => {
    mmPollTimers.delete(id);
    try {
      const prevCount =
        instances.value.find((item) => item.id === id)?.minimax_code_auth?.accounts.length ?? 0;
      const list = await api<Instance[]>('/instances');
      instances.value = list;
      const updated = list.find((item) => item.id === id);
      const nextCount = updated?.minimax_code_auth?.accounts.length ?? 0;
      if (nextCount > prevCount && updated) {
        showToast(`MiniMax Code「${updated.name}」新增授权账号成功`);
      }
      if (updated?.minimax_code_auth?.logins?.some((l) => l.status === 'pending')) {
        scheduleMiniMaxCodePoll(id);
      }
    } catch {
      scheduleMiniMaxCodePoll(id);
    }
  }, 2500);
  mmPollTimers.set(id, timer);
}

async function startMiniMaxCodeLogin(inst: Instance): Promise<void> {
  error.value = '';
  mmAuthBusy.value[inst.id] = true;
  try {
    const auth = await api<MiniMaxCodeAuthView>(`/instances/${inst.id}/minimax-code/login`, {
      method: 'POST',
    });
    patchMiniMaxCodeAuth(inst.id, auth);
    if (auth.logins?.some((l) => l.status === 'pending')) {
      scheduleMiniMaxCodePoll(inst.id);
    }
  } catch (e) {
    error.value = errorMessage(e);
  } finally {
    mmAuthBusy.value[inst.id] = false;
  }
}

async function cancelMiniMaxCodeLogin(inst: Instance, loginId: string): Promise<void> {
  error.value = '';
  mmAuthBusy.value[inst.id] = true;
  try {
    const auth = await api<MiniMaxCodeAuthView>(
      `/instances/${inst.id}/minimax-code/login/${encodeURIComponent(loginId)}`,
      { method: 'DELETE' },
    );
    patchMiniMaxCodeAuth(inst.id, auth);
    if (!auth.logins?.some((l) => l.status === 'pending')) {
      stopMiniMaxCodePoll(inst.id);
    }
  } catch (e) {
    error.value = errorMessage(e);
  } finally {
    mmAuthBusy.value[inst.id] = false;
  }
}

async function refreshMiniMaxCodeAccount(inst: Instance, accountId: string): Promise<void> {
  error.value = '';
  mmAuthBusy.value[inst.id] = true;
  try {
    const auth = await api<MiniMaxCodeAuthView>(
      `/instances/${inst.id}/minimax-code/accounts/${encodeURIComponent(accountId)}/refresh`,
      { method: 'POST' },
    );
    patchMiniMaxCodeAuth(inst.id, auth);
    showToast(`已刷新账号「${accountId}」的令牌与积分`);
  } catch (e) {
    error.value = errorMessage(e);
    await load();
  } finally {
    mmAuthBusy.value[inst.id] = false;
  }
}

async function checkinMiniMaxCodeAccount(inst: Instance, accountId: string): Promise<void> {
  error.value = '';
  mmChecking.value[inst.id] = true;
  try {
    const res = await api<{ outcome: string; credit: number; streak: number; message?: string }>(
      `/instances/${inst.id}/minimax-code/accounts/${encodeURIComponent(accountId)}/checkin`,
      { method: 'POST' },
    );
    await load();
    if (res.outcome === 'claimed') {
      showToast(`MiniMax Code 签到成功，获得 ${res.credit} 积分`);
    } else if (res.outcome === 'done') {
      showToast('该账号今日已签到');
    } else {
      showToast(res.message || '该账号今日暂不可签到');
    }
  } catch (e) {
    error.value = errorMessage(e);
  } finally {
    mmChecking.value[inst.id] = false;
  }
}

async function removeMiniMaxCodeAccount(
  inst: Instance,
  accountId: string,
  label: string,
): Promise<void> {
  if (!confirmAction(`确定移除 MiniMax Code 账号「${label}」吗？`)) {
    return;
  }
  error.value = '';
  mmAuthBusy.value[inst.id] = true;
  try {
    const auth = await api<MiniMaxCodeAuthView>(
      `/instances/${inst.id}/minimax-code/accounts/${encodeURIComponent(accountId)}`,
      { method: 'DELETE' },
    );
    patchMiniMaxCodeAuth(inst.id, auth);
    showToast(`已移除账号「${label}」`);
  } catch (e) {
    error.value = errorMessage(e);
  } finally {
    mmAuthBusy.value[inst.id] = false;
  }
}

/** 找到并原地更新列表里的接入点对象。 */
function patchInstanceAuth(id: number, auth: WorkBuddyAuthView): void {
  const inst = instances.value.find((item) => item.id === id);
  if (inst) {
    inst.workbuddy_auth = auth;
  }
}

function patchInstanceDeviceToken(id: number, dt: WorkBuddyDeviceTokenStatusView): void {
  const inst = instances.value.find((item) => item.id === id);
  if (inst?.workbuddy_auth) {
    inst.workbuddy_auth.device_token = dt;
    if (dt.accounts) {
      const byUID = new Map(dt.accounts.map((a) => [a.uid, a]));
      for (const acct of inst.workbuddy_auth.accounts) {
        const matched = byUID.get(acct.uid);
        if (matched) {
          acct.device_token_ready = matched.ready;
          acct.device_token_stale = Boolean(matched.stale);
          acct.device_token_source = matched.source;
          if (matched.profile) {
            acct.device_token_profile = matched.profile;
          } else {
            delete acct.device_token_profile;
          }
        }
      }
    }
  }
}

function stopWorkBuddyDeviceTokenPoll(id: number): void {
  const timer = wbDeviceTokenPollTimers.get(id);
  if (timer !== undefined) {
    window.clearTimeout(timer);
    wbDeviceTokenPollTimers.delete(id);
  }
  wbDeviceTokenPollErrors.delete(id);
}

function isBootstrapActive(state: string | undefined): boolean {
  return (
    state === 'downloading_sdk' ||
    state === 'extracting_sdk' ||
    state === 'downloading_node' ||
    state === 'initializing'
  );
}

function scheduleWorkBuddyDeviceTokenPoll(id: number): void {
  const prevTimer = wbDeviceTokenPollTimers.get(id);
  if (prevTimer !== undefined) {
    window.clearTimeout(prevTimer);
  }
  const timer = window.setTimeout(() => {
    void pollWorkBuddyDeviceTokenStatus(id);
  }, 2000);
  wbDeviceTokenPollTimers.set(id, timer);
}

async function pollWorkBuddyDeviceTokenStatus(id: number): Promise<void> {
  try {
    const dt = await api<WorkBuddyDeviceTokenStatusView>(`/instances/${id}/workbuddy/device-token`);
    wbDeviceTokenPollErrors.delete(id);
    patchInstanceDeviceToken(id, dt);
    if (
      isBootstrapActive(dt.bootstrap.state) ||
      (dt.config.sdk_enabled && !dt.ready && dt.sdk?.running)
    ) {
      scheduleWorkBuddyDeviceTokenPoll(id);
    } else {
      stopWorkBuddyDeviceTokenPoll(id);
    }
  } catch {
    const inst = instances.value.find((item) => item.id === id);
    const dt = inst?.workbuddy_auth?.device_token;
    const stillActive =
      isBootstrapActive(dt?.bootstrap.state) ||
      Boolean(dt?.config.sdk_enabled && !dt.ready && dt.sdk?.running);
    const count = (wbDeviceTokenPollErrors.get(id) ?? 0) + 1;
    if (stillActive && count < WB_DEVICE_TOKEN_POLL_MAX_ERRORS) {
      wbDeviceTokenPollErrors.set(id, count);
      scheduleWorkBuddyDeviceTokenPoll(id);
    } else {
      stopWorkBuddyDeviceTokenPoll(id);
    }
  }
}

function wbDeviceTokenStatusLabel(dt: WorkBuddyDeviceTokenStatusView | undefined): string {
  if (!dt) {
    return '未启用';
  }
  if (isBootstrapActive(dt.bootstrap.state)) {
    return '下载初始化中';
  }
  if (dt.ready) {
    return dt.stale ? '令牌陈旧' : '风控令牌就绪';
  }
  if (dt.config.sdk_enabled || dt.config.feeder_url) {
    return '待获取';
  }
  return '未启用';
}

function wbDeviceTokenStatusClass(dt: WorkBuddyDeviceTokenStatusView | undefined): string {
  if (!dt) {
    return 'off';
  }
  if (isBootstrapActive(dt.bootstrap.state)) {
    return 'accent';
  }
  if (dt.ready) {
    return dt.stale ? 'accent' : 'ok';
  }
  if (dt.bootstrap.state === 'error' || dt.sdk?.last_error || dt.feeder?.last_error) {
    return 'danger';
  }
  return 'off';
}

function wbDeviceTokenSourceLabel(source: string | undefined): string {
  switch (source) {
    case 'sdk':
      return '内置官方 SDK';
    case 'sdk_profile':
      return 'Wine 专属分区';
    case 'feeder':
      return 'HTTP Feeder';
    case 'feeder_profile':
      return 'Feeder 专属 Profile';
    case 'push_global':
    case 'push':
      return '全局推送';
    case 'push_account':
      return '按号推送';
    default:
      return '未配置';
  }
}

async function bootstrapWorkBuddySDK(inst: Instance, force = false): Promise<void> {
  wbDeviceTokenBusy.value = { ...wbDeviceTokenBusy.value, [inst.id]: true };
  wbErrors.value = omitKey(wbErrors.value, inst.id);
  try {
    const dt = await api<WorkBuddyDeviceTokenStatusView>(
      `/instances/${inst.id}/workbuddy/device-token/bootstrap`,
      {
        method: 'POST',
        body: JSON.stringify({ force, enable_sdk: true }),
      },
    );
    patchInstanceDeviceToken(inst.id, dt);
    scheduleWorkBuddyDeviceTokenPoll(inst.id);
    showToast(force ? '已开始重新下载官方 Turing SDK…' : '已开始下载并初始化官方 Turing SDK…');
  } catch (e) {
    wbErrors.value = { ...wbErrors.value, [inst.id]: errorMessage(e) };
  } finally {
    wbDeviceTokenBusy.value = omitKey(wbDeviceTokenBusy.value, inst.id);
  }
}

async function refreshWorkBuddyDeviceToken(inst: Instance): Promise<void> {
  wbDeviceTokenBusy.value = { ...wbDeviceTokenBusy.value, [inst.id]: true };
  wbErrors.value = omitKey(wbErrors.value, inst.id);
  try {
    const dt = await api<WorkBuddyDeviceTokenStatusView>(
      `/instances/${inst.id}/workbuddy/device-token/refresh`,
      { method: 'POST' },
    );
    patchInstanceDeviceToken(inst.id, dt);
    scheduleWorkBuddyDeviceTokenPoll(inst.id);
    showToast(`已触发「${inst.name}」风控令牌刷新`);
  } catch (e) {
    wbErrors.value = { ...wbErrors.value, [inst.id]: errorMessage(e) };
  } finally {
    wbDeviceTokenBusy.value = omitKey(wbDeviceTokenBusy.value, inst.id);
  }
}

async function rebootstrapCurrentModalSDK(): Promise<void> {
  const modal = wbDeviceTokenModal.value;
  if (!modal) {
    return;
  }
  const inst = instances.value.find((item) => item.id === modal.instanceId);
  if (!inst) {
    return;
  }
  await bootstrapWorkBuddySDK(inst, true);
}

function openWorkBuddyDeviceTokenModal(inst: Instance): void {
  const dt = inst.workbuddy_auth?.device_token;
  wbDeviceTokenModal.value = {
    instanceId: inst.id,
    instanceName: inst.name,
    sdkEnabled: dt?.config.sdk_enabled ?? false,
    sdkIntervalSecs: String(dt?.config.sdk_interval_secs ?? 240),
    clientPlatform: dt?.config.client_platform ?? '',
    feederUrl: dt?.config.feeder_url ?? '',
    feederApiKey: '',
    feederHasKey: dt?.config.feeder_has_key ?? false,
    clearFeederApiKey: false,
    feederDefaultProfile: dt?.config.feeder_default_profile ?? '',
    feederIntervalSecs: String(dt?.config.feeder_interval_secs ?? 120),
    allowPrivateFeeder: dt?.config.allow_private_feeder ?? false,
    hasPushToken: dt?.config.has_push_token ?? false,
    generatedPushToken: '',
    pushTokenBusy: false,
    pushToken: '',
    pushTtlSeconds: '600',
    saving: false,
    pushing: false,
    error: '',
  };
}

function workBuddyPusherCommand(instanceId: number, token: string): string {
  const origin = typeof window !== 'undefined' ? window.location.origin : 'http://127.0.0.1:8080';
  const tok = token || '<你的推票密钥>';
  return `llmgw workbuddy-pusher --url ${origin} --instance ${instanceId} --token ${tok}`;
}

async function generateWorkBuddyPushToken(): Promise<void> {
  const modal = wbDeviceTokenModal.value;
  if (!modal) {
    return;
  }
  if (modal.hasPushToken && !confirmAction('重新生成推票密钥会使旧密钥立即失效，确定继续？')) {
    return;
  }
  modal.pushTokenBusy = true;
  modal.error = '';
  try {
    const res = await api<WorkBuddyDeviceTokenConfigResponse>(
      `/instances/${modal.instanceId}/workbuddy/device-token/config`,
      {
        method: 'PUT',
        body: JSON.stringify({
          sdk_enabled: modal.sdkEnabled,
          sdk_interval_secs: Number(modal.sdkIntervalSecs.trim() || '240'),
          client_platform: modal.clientPlatform,
          feeder_url: modal.feederUrl.trim(),
          feeder_default_profile: modal.feederDefaultProfile.trim(),
          feeder_interval_secs: Number(modal.feederIntervalSecs.trim() || '120'),
          allow_private_feeder: modal.allowPrivateFeeder,
          generate_push_token: true,
        }),
      },
    );
    patchInstanceDeviceToken(modal.instanceId, res);
    modal.hasPushToken = res.config.has_push_token;
    modal.generatedPushToken = res.generated_push_token ?? '';
    showToast('已生成专用推票密钥（仅展示这一次，请及时复制）');
  } catch (e) {
    modal.error = errorMessage(e);
  } finally {
    modal.pushTokenBusy = false;
  }
}

async function clearWorkBuddyPushToken(): Promise<void> {
  const modal = wbDeviceTokenModal.value;
  if (!modal) {
    return;
  }
  if (
    !confirmAction('清除推票密钥后，远程 llmgw workbuddy-pusher 将无法继续推送令牌，确定清除？')
  ) {
    return;
  }
  modal.pushTokenBusy = true;
  modal.error = '';
  try {
    const res = await api<WorkBuddyDeviceTokenConfigResponse>(
      `/instances/${modal.instanceId}/workbuddy/device-token/config`,
      {
        method: 'PUT',
        body: JSON.stringify({
          sdk_enabled: modal.sdkEnabled,
          sdk_interval_secs: Number(modal.sdkIntervalSecs.trim() || '240'),
          client_platform: modal.clientPlatform,
          feeder_url: modal.feederUrl.trim(),
          feeder_default_profile: modal.feederDefaultProfile.trim(),
          feeder_interval_secs: Number(modal.feederIntervalSecs.trim() || '120'),
          allow_private_feeder: modal.allowPrivateFeeder,
          clear_push_token: true,
        }),
      },
    );
    patchInstanceDeviceToken(modal.instanceId, res);
    modal.hasPushToken = false;
    modal.generatedPushToken = '';
    showToast('已清除推票密钥');
  } catch (e) {
    modal.error = errorMessage(e);
  } finally {
    modal.pushTokenBusy = false;
  }
}

function closeWorkBuddyDeviceTokenModal(): void {
  wbDeviceTokenModal.value = null;
}

const currentDeviceTokenStatus = computed<WorkBuddyDeviceTokenStatusView | undefined>(() => {
  const modal = wbDeviceTokenModal.value;
  if (!modal) {
    return undefined;
  }
  return instances.value.find((item) => item.id === modal.instanceId)?.workbuddy_auth?.device_token;
});

async function saveWorkBuddyDeviceTokenConfig(): Promise<void> {
  const modal = wbDeviceTokenModal.value;
  if (!modal) {
    return;
  }
  const sdkInterval = Number(modal.sdkIntervalSecs.trim() || '240');
  const feederInterval = Number(modal.feederIntervalSecs.trim() || '120');
  if (!Number.isInteger(sdkInterval) || sdkInterval < 60 || sdkInterval > 600) {
    modal.error = 'SDK 刷新间隔需为 60~600 之间的整数秒';
    return;
  }
  if (!Number.isInteger(feederInterval) || feederInterval < 15 || feederInterval > 600) {
    modal.error = 'Feeder 刷新间隔需为 15~600 之间的整数秒';
    return;
  }
  modal.saving = true;
  modal.error = '';
  try {
    const dt = await api<WorkBuddyDeviceTokenStatusView>(
      `/instances/${modal.instanceId}/workbuddy/device-token/config`,
      {
        method: 'PUT',
        body: JSON.stringify({
          sdk_enabled: modal.sdkEnabled,
          sdk_interval_secs: sdkInterval,
          client_platform: modal.clientPlatform,
          feeder_url: modal.feederUrl.trim(),
          feeder_api_key: modal.feederApiKey.trim(),
          clear_feeder_api_key: modal.clearFeederApiKey,
          feeder_default_profile: modal.feederDefaultProfile.trim(),
          feeder_interval_secs: feederInterval,
          allow_private_feeder: modal.allowPrivateFeeder,
        }),
      },
    );
    patchInstanceDeviceToken(modal.instanceId, dt);
    if (modal.sdkEnabled || modal.feederUrl.trim()) {
      scheduleWorkBuddyDeviceTokenPoll(modal.instanceId);
    }
    showToast(`已保存「${modal.instanceName}」的风控令牌配置`);
    closeWorkBuddyDeviceTokenModal();
  } catch (e) {
    modal.error = errorMessage(e);
  } finally {
    modal.saving = false;
  }
}

async function pushGlobalWorkBuddyDeviceToken(): Promise<void> {
  const modal = wbDeviceTokenModal.value;
  if (!modal) {
    return;
  }
  const tok = modal.pushToken.trim();
  if (!tok) {
    modal.error = '请输入要推送的 X-Device-Token';
    return;
  }
  const ttl = Number(modal.pushTtlSeconds.trim() || '600');
  if (!Number.isInteger(ttl) || ttl < 0 || ttl > 86400) {
    modal.error = 'TTL 需为 0~86400 之间的整数秒（0 表示不设硬过期）';
    return;
  }
  modal.pushing = true;
  modal.error = '';
  try {
    const dt = await api<WorkBuddyDeviceTokenStatusView>(
      `/instances/${modal.instanceId}/workbuddy/device-token`,
      {
        method: 'PUT',
        body: JSON.stringify({ token: tok, ttl_seconds: ttl }),
      },
    );
    patchInstanceDeviceToken(modal.instanceId, dt);
    modal.pushToken = '';
    showToast('已推送全局风控令牌（仅驻内存）');
  } catch (e) {
    modal.error = errorMessage(e);
  } finally {
    modal.pushing = false;
  }
}

async function clearAllWorkBuddyDeviceTokenPushes(): Promise<void> {
  const modal = wbDeviceTokenModal.value;
  if (!modal) {
    return;
  }
  if (!confirmAction(`确定清除「${modal.instanceName}」的全部内存推送令牌？`)) {
    return;
  }
  modal.pushing = true;
  modal.error = '';
  try {
    const dt = await api<WorkBuddyDeviceTokenStatusView>(
      `/instances/${modal.instanceId}/workbuddy/device-token?all=1`,
      { method: 'DELETE' },
    );
    patchInstanceDeviceToken(modal.instanceId, dt);
    showToast('已清除全部内存推送令牌');
  } catch (e) {
    modal.error = errorMessage(e);
  } finally {
    modal.pushing = false;
  }
}

function openWorkBuddyAccountDeviceToken(inst: Instance, account: WorkBuddyAccountView): void {
  wbProxyEditor.value = null;
  wbDeviceTokenAccountEditor.value = {
    instanceId: inst.id,
    uid: account.uid,
    profile: account.device_token_profile ?? '',
    token: '',
    ttlSeconds: '600',
  };
}

function closeWorkBuddyAccountDeviceToken(): void {
  wbDeviceTokenAccountEditor.value = null;
}

async function saveWorkBuddyAccountProfile(inst: Instance, clear = false): Promise<void> {
  const editor = wbDeviceTokenAccountEditor.value;
  if (editor?.instanceId !== inst.id) {
    return;
  }
  wbBusy.value = { ...wbBusy.value, [inst.id]: true };
  wbErrors.value = omitKey(wbErrors.value, inst.id);
  try {
    const profile = clear ? '' : editor.profile.trim();
    const view = await api<WorkBuddyAuthView>(
      `/instances/${inst.id}/workbuddy/accounts/${encodeURIComponent(editor.uid)}/device-token-profile`,
      {
        method: 'PUT',
        body: JSON.stringify({ profile }),
      },
    );
    patchInstanceAuth(inst.id, view);
    closeWorkBuddyAccountDeviceToken();
    showToast(profile ? `已绑定账号 Profile：${profile}` : '已清除账号专属 Profile');
  } catch (e) {
    wbErrors.value = { ...wbErrors.value, [inst.id]: errorMessage(e) };
  } finally {
    wbBusy.value = omitKey(wbBusy.value, inst.id);
  }
}

async function pushWorkBuddyAccountDeviceToken(inst: Instance): Promise<void> {
  const editor = wbDeviceTokenAccountEditor.value;
  if (editor?.instanceId !== inst.id) {
    return;
  }
  const tok = editor.token.trim();
  if (!tok) {
    wbErrors.value = { ...wbErrors.value, [inst.id]: '请输入该账号的 X-Device-Token' };
    return;
  }
  const ttl = Number(editor.ttlSeconds.trim() || '600');
  if (!Number.isInteger(ttl) || ttl < 0 || ttl > 86400) {
    wbErrors.value = { ...wbErrors.value, [inst.id]: 'TTL 需为 0~86400 之间的整数秒' };
    return;
  }
  wbBusy.value = { ...wbBusy.value, [inst.id]: true };
  wbErrors.value = omitKey(wbErrors.value, inst.id);
  try {
    const dt = await api<WorkBuddyDeviceTokenStatusView>(
      `/instances/${inst.id}/workbuddy/accounts/${encodeURIComponent(editor.uid)}/device-token`,
      {
        method: 'PUT',
        body: JSON.stringify({ token: tok, ttl_seconds: ttl }),
      },
    );
    patchInstanceDeviceToken(inst.id, dt);
    editor.token = '';
    showToast(`已为账号 ${editor.uid} 推送风控令牌`);
  } catch (e) {
    wbErrors.value = { ...wbErrors.value, [inst.id]: errorMessage(e) };
  } finally {
    wbBusy.value = omitKey(wbBusy.value, inst.id);
  }
}

async function clearWorkBuddyAccountDeviceToken(inst: Instance, uid: string): Promise<void> {
  wbBusy.value = { ...wbBusy.value, [inst.id]: true };
  wbErrors.value = omitKey(wbErrors.value, inst.id);
  try {
    const dt = await api<WorkBuddyDeviceTokenStatusView>(
      `/instances/${inst.id}/workbuddy/accounts/${encodeURIComponent(uid)}/device-token`,
      { method: 'DELETE' },
    );
    patchInstanceDeviceToken(inst.id, dt);
    showToast(`已清除账号 ${uid} 的推送令牌`);
  } catch (e) {
    wbErrors.value = { ...wbErrors.value, [inst.id]: errorMessage(e) };
  } finally {
    wbBusy.value = omitKey(wbBusy.value, inst.id);
  }
}

function stopWorkBuddyPoll(id: number): void {
  const timer = wbPollTimers.get(id);
  if (timer !== undefined) {
    window.clearTimeout(timer);
    wbPollTimers.delete(id);
  }
}

function scheduleWorkBuddyPoll(id: number): void {
  stopWorkBuddyPoll(id);
  const timer = window.setTimeout(() => {
    void pollWorkBuddyStatus(id);
  }, 1500);
  wbPollTimers.set(id, timer);
}

async function pollWorkBuddyStatus(id: number): Promise<void> {
  try {
    const view = await api<WorkBuddyAuthView>(`/instances/${id}/workbuddy/login`);
    patchInstanceAuth(id, view);
    const hasPending = (view.logins ?? []).some((item) => item.status === 'pending');
    if (hasPending) {
      scheduleWorkBuddyPoll(id);
      return;
    }
    wbErrors.value = { ...wbErrors.value, [id]: '' };
    await load();
  } catch (e) {
    wbErrors.value = { ...wbErrors.value, [id]: errorMessage(e) };
  }
}

function isTrustedWorkBuddyAuthUrl(raw?: string): boolean {
  if (!raw) return false;
  try {
    const parsed = new URL(raw);
    if (parsed.protocol !== 'https:') return false;
    const host = parsed.hostname.toLowerCase();
    return host === 'workbuddy.cn' || host.endsWith('.workbuddy.cn');
  } catch {
    return false;
  }
}

async function startWorkBuddyLogin(inst: Instance): Promise<void> {
  wbErrors.value = { ...wbErrors.value, [inst.id]: '' };
  wbStarting.value = { ...wbStarting.value, [inst.id]: true };
  try {
    const proxyUrl = (wbLoginProxy.value[inst.id] ?? '').trim();
    const res = await api<WorkBuddyLoginResponse>(`/instances/${inst.id}/workbuddy/login`, {
      method: 'POST',
      body: JSON.stringify({ proxy_url: proxyUrl }),
    });
    const current = instances.value.find((item) => item.id === inst.id)?.workbuddy_auth;
    patchInstanceAuth(inst.id, {
      status: 'pending',
      accounts: current?.accounts ?? [],
      logins: [
        ...(current?.logins ?? []),
        {
          login_id: res.login_id,
          auth_url: res.auth_url,
          status: 'pending',
          ...(res.proxy_url ? { proxy_url: res.proxy_url } : {}),
          ...(res.proxy_has_auth ? { proxy_has_auth: res.proxy_has_auth } : {}),
        },
      ],
    });
    wbLoginProxy.value = omitKey(wbLoginProxy.value, inst.id);
    scheduleWorkBuddyPoll(inst.id);
  } catch (e) {
    wbErrors.value = { ...wbErrors.value, [inst.id]: errorMessage(e) };
  } finally {
    wbStarting.value = omitKey(wbStarting.value, inst.id);
  }
}

function openWorkBuddyAccountProxy(inst: Instance, account: WorkBuddyAccountView): void {
  wbErrors.value = { ...wbErrors.value, [inst.id]: '' };
  wbProxyEditor.value = {
    instanceId: inst.id,
    uid: account.uid,
    value: account.proxy_has_auth ? '' : (account.proxy_url ?? ''),
    hasAuth: Boolean(account.proxy_has_auth),
  };
}

function closeWorkBuddyAccountProxy(): void {
  wbProxyEditor.value = null;
}

async function saveWorkBuddyAccountProxy(inst: Instance, clear = false): Promise<void> {
  const editor = wbProxyEditor.value;
  if (!editor) {
    return;
  }
  if (editor.instanceId !== inst.id) {
    return;
  }
  if (!clear && editor.hasAuth && editor.value.trim() === '') {
    wbErrors.value = {
      ...wbErrors.value,
      [inst.id]: '当前已配置含密码代理；如需保留原配置请取消，如需清空请点击「清除」',
    };
    return;
  }
  wbErrors.value = { ...wbErrors.value, [inst.id]: '' };
  wbBusy.value = { ...wbBusy.value, [inst.id]: true };
  try {
    const proxyUrl = clear ? '' : editor.value.trim();
    const view = await api<WorkBuddyAuthView>(
      `/instances/${inst.id}/workbuddy/accounts/${encodeURIComponent(editor.uid)}/proxy`,
      {
        method: 'PUT',
        body: JSON.stringify({ proxy_url: proxyUrl }),
      },
    );
    patchInstanceAuth(inst.id, view);
    wbProxyEditor.value = null;
    showToast(proxyUrl ? `已更新账号 ${editor.uid} 代理` : `已清除账号 ${editor.uid} 独立代理`);
  } catch (e) {
    wbErrors.value = { ...wbErrors.value, [inst.id]: errorMessage(e) };
  } finally {
    wbBusy.value = omitKey(wbBusy.value, inst.id);
  }
}

function workBuddyDeadTitle(account: WorkBuddyAccountView): string {
  const parts: string[] = [];
  if (account.session_dead_reason) {
    parts.push(account.session_dead_reason);
  }
  if (account.session_dead_at) {
    parts.push(`检测于 ${formatTime(account.session_dead_at)}`);
  }
  return parts.join(' · ') || '登录会话已被上游吊销，请重新登录';
}

async function cancelWorkBuddyLogin(inst: Instance, loginId: string): Promise<void> {
  try {
    const view = await api<WorkBuddyAuthView>(
      `/instances/${inst.id}/workbuddy/login/${encodeURIComponent(loginId)}`,
      {
        method: 'DELETE',
      },
    );
    patchInstanceAuth(inst.id, view);
    if (!(view.logins ?? []).some((item) => item.status === 'pending')) {
      stopWorkBuddyPoll(inst.id);
    }
  } catch (e) {
    wbErrors.value = { ...wbErrors.value, [inst.id]: errorMessage(e) };
  }
}

async function logoutWorkBuddyAccount(inst: Instance, uid: string): Promise<void> {
  wbErrors.value = { ...wbErrors.value, [inst.id]: '' };
  wbBusy.value = { ...wbBusy.value, [inst.id]: true };
  try {
    const view = await api<WorkBuddyAuthView>(
      `/instances/${inst.id}/workbuddy/accounts/${encodeURIComponent(uid)}`,
      {
        method: 'DELETE',
      },
    );
    patchInstanceAuth(inst.id, view);
    await load();
    showToast(`已退出 WorkBuddy 账号 ${uid}`);
  } catch (e) {
    wbErrors.value = { ...wbErrors.value, [inst.id]: errorMessage(e) };
  } finally {
    wbBusy.value = omitKey(wbBusy.value, inst.id);
  }
}

async function clearWorkBuddyLogins(inst: Instance): Promise<void> {
  try {
    const view = await api<WorkBuddyAuthView>(`/instances/${inst.id}/workbuddy/login`, {
      method: 'DELETE',
    });
    patchInstanceAuth(inst.id, view);
    stopWorkBuddyPoll(inst.id);
  } catch (e) {
    wbErrors.value = { ...wbErrors.value, [inst.id]: errorMessage(e) };
  }
}

async function logoutWorkBuddy(inst: Instance): Promise<void> {
  wbErrors.value = { ...wbErrors.value, [inst.id]: '' };
  wbBusy.value = { ...wbBusy.value, [inst.id]: true };
  stopWorkBuddyPoll(inst.id);
  try {
    const view = await api<WorkBuddyAuthView>(`/instances/${inst.id}/workbuddy/logout`, {
      method: 'POST',
    });
    patchInstanceAuth(inst.id, view);
    await load();
    showToast(`已退出 WorkBuddy「${inst.name}」的登录`);
  } catch (e) {
    wbErrors.value = { ...wbErrors.value, [inst.id]: errorMessage(e) };
  } finally {
    wbBusy.value = omitKey(wbBusy.value, inst.id);
  }
}

async function refreshWorkBuddyToken(inst: Instance): Promise<void> {
  wbErrors.value = { ...wbErrors.value, [inst.id]: '' };
  wbBusy.value = { ...wbBusy.value, [inst.id]: true };
  try {
    const view = await api<WorkBuddyAuthView>(`/instances/${inst.id}/workbuddy/refresh`, {
      method: 'POST',
    });
    patchInstanceAuth(inst.id, view);
    await load();
    showToast(`已刷新 WorkBuddy「${inst.name}」的令牌`);
  } catch (e) {
    wbErrors.value = { ...wbErrors.value, [inst.id]: errorMessage(e) };
  } finally {
    wbBusy.value = omitKey(wbBusy.value, inst.id);
  }
}

function wbStatusLabel(status: WorkBuddyAuthView['status'] | undefined): string {
  switch (status) {
    case 'authenticated':
      return '已登录';
    case 'pending':
      return '等待登录';
    case 'expired':
      return '已过期';
    case 'error':
      return '异常';
    default:
      return '未登录';
  }
}

function shortDeviceID(id: string | undefined): string {
  return id ? id.slice(0, 8) : '';
}

function formatWorkBuddyCredits(credits: WorkBuddyCreditsInfo | undefined): string {
  if (!credits) {
    return '';
  }
  if (credits.unlimited) {
    return '积分无限';
  }
  return `积分剩余 ${credits.remaining}/${credits.total}`;
}

function workBuddyCreditsTitle(credits: WorkBuddyCreditsInfo | undefined): string {
  if (!credits) {
    return '';
  }
  const parts: string[] = [];
  if (credits.plan) {
    parts.push(credits.plan);
  }
  if (credits.earliest_expiry) {
    parts.push(`最近过期 ${formatTime(credits.earliest_expiry)}`);
  }
  const nearest = credits.expiring_packages?.[0];
  if (nearest) {
    const label = nearest.package_name || nearest.package_code || '积分包';
    parts.push(`${label} 剩余 ${Math.round(nearest.remaining * 100) / 100}`);
  }
  if (credits.updated_at) {
    parts.push(`更新于 ${formatTime(credits.updated_at)}`);
  }
  return parts.join(' · ');
}

function workBuddyCheckinTitle(status: WorkBuddyCheckinStatus | undefined): string {
  if (!status) {
    return '';
  }
  const parts: string[] = [];
  if (typeof status.activity_name === 'string' && status.activity_name) {
    parts.push(status.activity_name);
  }
  parts.push(`连续签到 ${status.streak_days} 天`);
  parts.push(`累计 ${status.cumulative_days} 天`);
  if (status.next_streak_day > 0) {
    parts.push(`下一连签里程碑第 ${status.next_streak_day} 天`);
  }
  if (status.total_credits > 0) {
    parts.push(`累计签到积分 ${status.total_credits}`);
  }
  const milestones = status.milestones ?? [];
  if (milestones.length) {
    const claimed = milestones.filter((item) => item.claimed).length;
    parts.push(`里程碑已领 ${claimed}/${milestones.length}`);
  }
  if (status.tier_info) {
    parts.push(
      `当前档位 每日 ${status.tier_info.current.daily_credit} / 上限 ${status.tier_info.current.max_credits}`,
    );
  }
  if (status.updated_at) {
    parts.push(`更新于 ${formatTime(status.updated_at)}`);
  }
  return parts.join(' · ');
}

function workBuddyTravelLabel(status: WorkBuddyTravelStatus | undefined): string {
  if (!status) {
    return '';
  }
  switch (status.state) {
    case 'traveling':
      return '猫猫旅行中';
    case 'arrived':
      return '猫猫已返航';
    case 'idle':
      return status.daily_limit_reached ? '猫猫今日已出行' : '猫猫待出发';
    default:
      return `猫猫${status.state}`;
  }
}

function workBuddyTravelTitle(status: WorkBuddyTravelStatus | undefined): string {
  if (!status) {
    return '';
  }
  const parts: string[] = [workBuddyTravelLabel(status)];
  if (status.state === 'traveling' && status.arrive_at) {
    parts.push(`预计返航 ${formatTime(new Date(status.arrive_at * 1000).toISOString())}`);
  }
  if (status.reward_credit) {
    parts.push(`奖励 ${status.reward_credit} 积分`);
  }
  if (status.reward_energy) {
    parts.push(`奖励 ${status.reward_energy} 能量`);
  }
  if (status.updated_at) {
    parts.push(`更新于 ${formatTime(status.updated_at)}`);
  }
  return parts.join(' · ');
}

function wbStatusClass(status: WorkBuddyAuthView['status'] | undefined): string {
  switch (status) {
    case 'authenticated':
      return 'ok';
    case 'pending':
      return 'accent';
    case 'expired':
    case 'error':
      return 'danger';
    default:
      return '';
  }
}

/** 刷新列表与额度。 */
async function refresh() {
  await load();
  await loadQuota();
}

/** 页面重新可见时立刻刷新额度。 */
function onVisibilityChange() {
  if (document.visibilityState === 'visible') {
    void loadQuota();
  }
}

onMounted(async () => {
  await loadPresets();
  await load();
  await loadQuota();
  quotaTimer = window.setInterval(() => {
    // 页面在后台时不打扰上游。
    if (document.visibilityState === 'visible') {
      void loadQuota();
    }
  }, QUOTA_POLL_MS);
  tickTimer = window.setInterval(() => {
    now.value = Date.now();
  }, QUOTA_TICK_MS);
  document.addEventListener('visibilitychange', onVisibilityChange);
});

onUnmounted(() => {
  if (quotaTimer !== undefined) {
    window.clearInterval(quotaTimer);
  }
  if (tickTimer !== undefined) {
    window.clearInterval(tickTimer);
  }
  for (const timer of wbPollTimers.values()) {
    window.clearTimeout(timer);
  }
  wbPollTimers.clear();
  for (const timer of traePollTimers.values()) {
    window.clearTimeout(timer);
  }
  traePollTimers.clear();
  for (const timer of mmPollTimers.values()) {
    window.clearTimeout(timer);
  }
  mmPollTimers.clear();
  for (const timer of wbDeviceTokenPollTimers.values()) {
    window.clearTimeout(timer);
  }
  wbDeviceTokenPollTimers.clear();
  wbDeviceTokenPollErrors.clear();
  document.removeEventListener('visibilitychange', onVisibilityChange);
});
</script>

<template>
  <section class="page">
    <div class="page-head">
      <div class="page-title-group">
        <h2>上游接入点</h2>
        <p class="page-desc">
          管理物理上游（厂商端点 + API Key）与套餐额度，在「模型」页引用接入点组成主备链路。
        </p>
      </div>
      <div class="row">
        <button type="button" class="ghost" :disabled="loading" @click="refresh">
          <AppIcon name="refresh" :size="14" />
          <span>刷新</span>
        </button>
        <button type="button" class="primary" @click="openCreate">
          <AppIcon name="plus" :size="14" />
          <span>新增接入点</span>
        </button>
      </div>
    </div>

    <p v-if="error && !editing" class="error">{{ error }}</p>
    <p v-if="quotaError" class="alert warn">额度查询失败：{{ quotaError }}</p>

    <div v-if="loading" class="card stack">
      <div class="skeleton-line" style="width: 36%" />
      <div class="skeleton-line" style="width: 72%" />
      <div class="skeleton-line" style="width: 54%" />
    </div>

    <div v-else-if="!instances.length" class="card empty-state">
      <span class="empty-icon"><AppIcon name="instances" :size="18" /></span>
      <p>还没有配置上游接入点</p>
      <button type="button" class="primary sm" @click="openCreate">
        <AppIcon name="plus" :size="14" />
        <span>新增第一个接入点</span>
      </button>
    </div>

    <div v-if="instances.length && !loading" class="overview-strip" aria-label="接入点概览">
      <div class="strip-item">
        <span class="strip-dot accent" aria-hidden="true" />
        <span class="muted small">已配置接入点</span>
        <strong class="tabular">{{ instances.length }}</strong>
      </div>
      <span class="strip-sep" aria-hidden="true" />
      <div class="strip-item">
        <span class="strip-dot ok" aria-hidden="true" />
        <span class="muted small">活跃账号池</span>
        <strong class="tabular">{{ activePoolStats.pools }}</strong>
        <span class="muted small">（共 {{ activePoolStats.totalAccounts }} 账号）</span>
      </div>
      <span class="strip-sep" aria-hidden="true" />
      <div class="strip-item">
        <span
          class="strip-dot"
          :class="breakerIssueCount > 0 ? 'danger' : 'muted'"
          aria-hidden="true"
        />
        <span class="muted small">熔断异常</span>
        <strong class="tabular" :class="{ 'status-bad': breakerIssueCount > 0 }">
          {{ breakerIssueCount }}
        </strong>
      </div>
    </div>

    <div
      v-for="inst in instances"
      :key="inst.id"
      class="card entity-card instance-card"
      :class="{ 'is-degraded': Boolean(inst.breaker?.open) }"
    >
      <div class="entity-head instance-card-head">
        <div class="row instance-title-row">
          <span
            class="instance-health-dot"
            :class="
              inst.breaker?.open
                ? 'danger'
                : (inst.breaker?.failures ?? 0) > 0
                  ? 'warn'
                  : isAccountPoolInstance(inst) && accountPoolCount(inst) === 0
                    ? 'muted'
                    : 'ok'
            "
            aria-hidden="true"
          />
          <h3>{{ inst.name }}</h3>
          <span class="badge" :class="{ builtin: inst.source === 'builtin' }">
            {{ inst.source === 'builtin' ? '内置' : '自定义' }}
          </span>
          <span v-if="isAccountPoolInstance(inst)" class="badge accent">账号池</span>
          <span v-else-if="inst.preset === 'magpie'" class="badge">自托管</span>
          <span v-else-if="inst.preset_name" class="badge">{{ inst.preset_name }}</span>

          <span v-if="inst.breaker?.open" class="badge danger">
            熔断冷却中 · {{ inst.breaker.cooldown_secs ?? 0 }}s
          </span>
          <span v-else-if="(inst.breaker?.failures ?? 0) > 0" class="badge warn">
            连续失败 {{ inst.breaker?.failures }} 次
          </span>
          <span
            v-else-if="isAccountPoolInstance(inst)"
            class="badge"
            :class="accountPoolCount(inst) > 0 ? 'ok' : 'off'"
          >
            {{ accountPoolCount(inst) > 0 ? `${accountPoolCount(inst)} 账号在线` : '待登录' }}
          </span>
          <span v-else-if="!inst.allow_private_upstream" class="badge ok">健康</span>

          <span v-if="inst.allow_private_upstream" class="badge danger">允许内网</span>
        </div>

        <div class="row instance-card-actions">
          <button
            v-if="inst.breaker?.open || (inst.breaker?.failures ?? 0) > 0"
            type="button"
            class="ghost sm"
            @click="resetBreaker(inst)"
          >
            <AppIcon name="refresh" :size="13" />
            <span>重置熔断</span>
          </button>
          <button
            v-if="canOpenMagpieWeb(inst)"
            type="button"
            class="ghost sm"
            @click="magpieWebOpen = inst"
          >
            <AppIcon name="external" :size="13" />
            <span>打开 Magpie</span>
          </button>
          <button
            v-if="isAccountPoolInstance(inst)"
            type="button"
            class="ghost sm"
            @click="openAccountDrawer(inst)"
          >
            <AppIcon name="lock" :size="13" />
            <span>管理账号</span>
          </button>
          <button
            type="button"
            class="ghost sm"
            :disabled="Boolean(testingIds[inst.id])"
            @click="testInstance(inst)"
          >
            <AppIcon name="activity" :size="13" />
            <span>{{ testingIds[inst.id] ? '测试中…' : '测试' }}</span>
          </button>
          <button type="button" class="ghost sm" @click="openEdit(inst)">
            <AppIcon name="edit" :size="13" />
            <span>编辑</span>
          </button>
          <button
            type="button"
            class="ghost danger sm"
            :aria-label="`删除接入点 ${inst.name}`"
            @click="remove(inst)"
          >
            <AppIcon name="trash" :size="13" />
          </button>
        </div>
      </div>

      <div class="instance-body-grid">
        <div class="instance-body-col">
          <span class="instance-col-label">接入端点</span>
          <div class="endpoint-list">
            <div v-if="inst.key_hint" class="endpoint-line">
              <code class="key-pill">{{ inst.key_hint }}</code>
            </div>
            <div
              v-for="ep in inst.endpoints"
              :key="`${ep.protocol}:${ep.base_url}`"
              class="endpoint-line"
            >
              <span class="badge" :class="ep.protocol">{{ ep.protocol }}</span>
              <code class="endpoint-url">{{ ep.base_url }}</code>
              <CopyButton :text="ep.base_url" icon-only toast-message="Base URL 已复制" />
            </div>
          </div>
        </div>
        <div class="instance-body-col">
          <span class="instance-col-label">可用模型（点击测试）</span>
          <div class="tag-list">
            <span v-if="!inst.models.length" class="muted small">未声明支持的模型</span>
            <button
              v-for="model in inst.models"
              :key="model"
              type="button"
              class="tag tag-btn"
              :class="{ 'is-testing': Boolean(modelTestingKeys[modelTestKey(inst.id, model)]) }"
              :disabled="Boolean(modelTestingKeys[modelTestKey(inst.id, model)])"
              :title="`点击测试模型 ${model} 的连通性`"
              @click="testModel(inst, model)"
            >
              <span>{{ model }}</span>
              <span
                v-if="modelTestingKeys[modelTestKey(inst.id, model)]"
                class="muted"
                style="font-size: 11px"
              >
                测试中…
              </span>
            </button>
          </div>
        </div>
      </div>

      <div
        v-if="isAccountPoolInstance(inst) && instanceAutomationSummary(inst)"
        class="instance-summary-line"
      >
        <AppIcon name="check" :size="13" />
        <span>{{ instanceAutomationSummary(inst) }}</span>
      </div>

      <div
        v-if="testResults[inst.id] || testErrors[inst.id] || instanceModelTestList(inst.id).length"
        class="quota-box"
      >
        <div class="row space-between">
          <span class="quota-title">连通性测试</span>
          <button
            type="button"
            class="icon-btn"
            aria-label="关闭测试结果"
            @click="clearCardTest(inst.id)"
          >
            <AppIcon name="close" :size="13" />
          </button>
        </div>
        <p v-if="testErrors[inst.id]" class="small status-bad">{{ testErrors[inst.id] }}</p>
        <div
          v-for="ep in testResults[inst.id]?.endpoints ?? []"
          :key="`${ep.protocol}:${ep.base_url}`"
          class="row small"
          style="flex-wrap: wrap; gap: 8px"
        >
          <span class="badge" :class="ep.protocol">{{ ep.protocol }}</span>
          <span class="badge" :class="testStatusClass(ep.status)">
            {{ testStatusLabel(ep.status) }}
          </span>
          <span class="mono muted">{{ formatMs(ep.latency_ms) }}</span>
          <span>{{ ep.message }}</span>
        </div>
        <div
          v-for="mr in instanceModelTestList(inst.id)"
          :key="`model:${mr.model}`"
          class="row small"
          style="flex-wrap: wrap; gap: 8px"
        >
          <span class="badge" :class="mr.protocol">{{ mr.protocol }}</span>
          <code class="tag">{{ mr.model }}</code>
          <span class="badge" :class="testStatusClass(mr.status)">
            {{ testStatusLabel(mr.status) }}
          </span>
          <span class="mono muted">{{ formatMs(mr.latency_ms) }}</span>
          <span>{{ mr.message }}</span>
        </div>
      </div>

      <div
        v-if="
          cardAccountQuotas(inst).length ||
          (!isLoomyInstance(inst) &&
            !isAutoClawInstance(inst) &&
            (quotaWindows(inst).length ||
              (quotaCredits(inst) && !(inst.minimax_code_auth?.accounts.length ?? 0)) ||
              quotaMessage(inst)))
        "
        class="quota-box"
      >
        <span class="quota-title">套餐额度</span>
        <p
          v-if="!isLoomyInstance(inst) && !isAutoClawInstance(inst) && quotaMessage(inst)"
          class="small status-bad"
        >
          {{ quotaMessage(inst) }}
        </p>
        <template v-if="!isLoomyInstance(inst) && !isAutoClawInstance(inst)">
          <div v-for="w in quotaWindows(inst)" :key="w.id" class="quota-row">
            <span class="quota-label">{{ w.label }}</span>
            <span class="quota-track">
              <span
                class="quota-fill"
                :class="quotaLevel(w.used_pct)"
                :style="{ width: quotaWidth(w.used_pct) }"
              />
            </span>
            <span class="quota-value">
              已用 {{ quotaPercent(w.used_pct) }}
              <span class="muted">· {{ quotaCountdown(w.resets_at) }}</span>
            </span>
          </div>
          <div
            v-if="quotaCredits(inst) && !(inst.minimax_code_auth?.accounts.length ?? 0)"
            class="quota-row"
          >
            <span class="quota-label">积分</span>
            <span class="quota-track">
              <span
                class="quota-fill"
                :class="quotaLevel(quotaCredits(inst)?.used_pct ?? 0)"
                :style="{ width: quotaWidth(quotaCredits(inst)?.used_pct ?? 0) }"
              />
            </span>
            <span class="quota-value">
              余额 {{ quotaCredits(inst)?.balance }}
              <span class="muted">
                · 已用 {{ formatNumber(quotaCredits(inst)?.used) }}/{{
                  formatNumber(quotaCredits(inst)?.total)
                }}
              </span>
              <span v-if="quotaCredits(inst)?.free" class="muted"> · 含签到积分</span>
            </span>
          </div>
        </template>
        <div v-for="row in cardAccountQuotas(inst)" :key="row.key" class="quota-row">
          <span class="quota-label">{{ row.label }}</span>
          <span v-if="row.showBar" class="quota-track">
            <span
              class="quota-fill"
              :class="quotaLevel(row.pct)"
              :style="{ width: quotaWidth(row.pct) }"
            />
          </span>
          <span class="quota-value">
            {{ row.valueText }}
            <span v-if="row.metaText" class="muted"> · {{ row.metaText }}</span>
          </span>
        </div>
      </div>

      <div class="entity-meta-bar instance-meta-bar">
        <div class="row instance-meta-items">
          <span>熔断：连续失败 {{ inst.max_fails }} 次冷却 {{ inst.cooldown_secs }}s</span>
          <span>超时：{{ inst.timeout_secs > 0 ? `${inst.timeout_secs}s` : '全局默认' }}</span>
          <span v-if="inst.failover_statuses.length">
            额外切换：{{ inst.failover_statuses.join(', ') }}
          </span>
          <span v-if="inst.proxy_url">
            代理：<code>{{ inst.proxy_url }}</code>
          </span>
        </div>
        <div v-if="usedBy(inst.name).length" class="row instance-meta-refs">
          <span class="muted">引用模型：</span>
          <code v-for="mName in usedBy(inst.name)" :key="mName">{{ mName }}</code>
        </div>
      </div>
    </div>

    <AccountPoolDrawer
      v-if="activeDrawerInstance"
      :title="`管理账号 · ${activeDrawerInstance.name}`"
      :subtitle="drawerSubtitle(activeDrawerInstance)"
      :badges="['内置端点', '账号池']"
      @close="closeAccountDrawer"
    >
      <template v-for="inst in [activeDrawerInstance]" :key="inst.id">
        <div v-if="isTraeInstance(inst)" class="pool-panel">
          <div class="pool-panel-head">
            <div class="row" style="gap: 8px; flex-wrap: wrap">
              <span class="pool-panel-title">Trae CN 账号池</span>
              <span
                class="badge"
                :class="traeStatusClass(inst.trae_auth?.status, inst.trae_auth?.accounts?.length)"
              >
                {{ traeStatusLabel(inst.trae_auth?.status, inst.trae_auth?.accounts?.length) }}
              </span>
            </div>
            <div class="row" style="gap: 6px; flex-wrap: wrap">
              <button
                v-if="accountPoolCount(inst) > 0"
                type="button"
                class="ghost sm"
                :disabled="Boolean(traeChecking[inst.id])"
                @click="checkinTrae(inst)"
              >
                <AppIcon name="check" :size="13" />
                <span>{{ traeChecking[inst.id] ? '签到中…' : '全部签到' }}</span>
              </button>
              <button
                type="button"
                class="primary sm"
                :disabled="Boolean(traeLoggingIn[inst.id])"
                @click="loginTrae(inst)"
              >
                <AppIcon name="plus" :size="13" />
                <span>{{ traeLoggingIn[inst.id] ? '拉起中…' : '添加账号' }}</span>
              </button>
            </div>
          </div>

          <div v-if="inst.trae_auth?.status === 'pending'" class="pool-subcard">
            <div class="field-hint">
              请在浏览器中完成 Trae CN
              授权；若网关部署在远程/容器内导致无法自动回跳，请复制浏览器地址栏中的回调 URL
              粘贴到下方完成登录。
              <a
                v-if="inst.trae_auth.auth_url"
                :href="inst.trae_auth.auth_url"
                target="_blank"
                rel="noopener noreferrer"
              >
                重新打开授权页面
              </a>
            </div>
            <div class="row" style="gap: 8px; flex-wrap: wrap; align-items: center">
              <label :for="`trae-callback-${inst.id}`" class="field-hint" style="margin: 0">
                回调 URL
              </label>
              <input
                :id="`trae-callback-${inst.id}`"
                v-model="traeCallbackURLs[inst.id]"
                type="text"
                placeholder="粘贴回调 URL（如 http://127.0.0.1:.../authorize?userJwt=...）"
                style="flex: 1; min-width: 220px"
                autocomplete="off"
                @keyup.enter="submitTraeCallback(inst)"
              />
              <button
                class="primary sm"
                type="button"
                :disabled="
                  Boolean(traeSubmittingCallback[inst.id]) ||
                  !(traeCallbackURLs[inst.id] ?? '').trim()
                "
                @click="submitTraeCallback(inst)"
              >
                {{ traeSubmittingCallback[inst.id] ? '提交中…' : '完成登录' }}
              </button>
            </div>
          </div>

          <div v-if="(inst.trae_auth?.accounts?.length ?? 0) > 0" class="pool-account-list">
            <div
              v-for="(acct, acctIdx) in inst.trae_auth?.accounts ?? []"
              :key="traeAccountKey(acct) || acctIdx"
              class="pool-account-card"
            >
              <div class="row space-between" style="gap: 8px; flex-wrap: wrap">
                <div class="row" style="gap: 6px; flex-wrap: wrap">
                  <strong class="small">{{ acct.name || acct.uid || 'Trae 账号' }}</strong>
                  <span class="badge" :class="traeStatusClass(acct.status, acct.has_token ? 1 : 0)">
                    {{ acct.status === 'expired' ? '已过期' : acct.has_token ? '有效' : '无令牌' }}
                  </span>
                </div>
                <div class="row" style="gap: 6px">
                  <button
                    type="button"
                    class="ghost sm"
                    :disabled="!traeAccountKey(acct)"
                    @click="refreshTraeAccount(inst, traeAccountKey(acct))"
                  >
                    刷新
                  </button>
                  <button
                    type="button"
                    class="ghost sm"
                    :disabled="!traeAccountKey(acct) || Boolean(traeChecking[inst.id])"
                    @click="checkinTrae(inst, traeAccountKey(acct))"
                  >
                    签到
                  </button>
                  <button
                    type="button"
                    class="ghost danger sm"
                    :disabled="!traeAccountKey(acct)"
                    @click="
                      removeTraeAccount(
                        inst,
                        traeAccountKey(acct),
                        acct.name || acct.uid || acct.device_id || 'Trae 账号',
                      )
                    "
                  >
                    移除
                  </button>
                </div>
              </div>
              <div class="pool-account-meta">
                <span v-if="acct.uid">
                  UID <code>{{ acct.uid }}</code>
                </span>
                <span v-if="acct.device_id">
                  · 设备 <code>{{ acct.device_id }}</code>
                </span>
                <span v-if="acct.expires_at">· 至 {{ formatTraeExpiry(acct.expires_at) }}</span>
                <span v-if="acct.last_checkin_date">
                  · 签到 {{ acct.last_checkin_date }}
                  <template v-if="acct.last_checkin_outcome === 'claimed'">
                    (+{{ acct.last_checkin_credit ?? 0 }})
                  </template>
                  <template v-else-if="acct.last_checkin_outcome === 'done'">(已签)</template>
                  <template v-else-if="acct.last_checkin_outcome === 'ineligible'">(跳过)</template>
                </span>
              </div>
              <p v-if="acct.last_error" class="small status-bad">{{ acct.last_error }}</p>
            </div>
          </div>
          <div v-else-if="inst.trae_auth?.status !== 'pending'" class="field-hint">
            暂无已登录账号，请点击右上角「添加账号」完成浏览器 OAuth 授权。
          </div>
          <p v-if="inst.trae_auth?.last_error" class="small status-bad">
            {{ inst.trae_auth.last_error }}
          </p>
        </div>

        <LoomyAccountPool
          v-if="isLoomyInstance(inst)"
          :instance-id="inst.id"
          :instance-name="inst.name"
          :auth="inst.loomy_auth"
          @updated="(auth) => onLoomyUpdated(inst.id, auth)"
        />
        <AutoClawAccountPool
          v-if="isAutoClawInstance(inst)"
          :instance-id="inst.id"
          :instance-name="inst.name"
          :auth="inst.autoclaw_auth"
          @updated="(auth) => onAutoClawUpdated(inst.id, auth)"
        />
        <AtomCodeAccountPool
          v-if="isAtomCodeInstance(inst)"
          :instance-id="inst.id"
          :instance-name="inst.name"
          :auth="inst.atomcode_auth"
          @updated="(auth) => onAtomCodeUpdated(inst.id, auth)"
        />

        <div v-if="isMiniMaxCodeInstance(inst)" class="pool-panel">
          <div class="pool-panel-head">
            <div class="row" style="gap: 8px; flex-wrap: wrap">
              <span class="pool-panel-title">MiniMax Code 账号池</span>
              <span class="badge" :class="mmStatusClass(inst.minimax_code_auth?.status)">
                {{
                  inst.minimax_code_auth?.accounts.length
                    ? `${inst.minimax_code_auth.accounts.length} 个账号`
                    : mmStatusLabel(inst.minimax_code_auth?.status)
                }}
              </span>
            </div>
            <div class="row" style="gap: 6px; flex-wrap: wrap">
              <button
                v-if="accountPoolCount(inst) > 0"
                type="button"
                class="ghost sm"
                :disabled="Boolean(mmChecking[inst.id])"
                @click="checkinMiniMaxCode(inst)"
              >
                <AppIcon name="check" :size="13" />
                <span>{{ mmChecking[inst.id] ? '签到中…' : '全部签到' }}</span>
              </button>
              <button
                type="button"
                class="primary sm"
                :disabled="Boolean(mmAuthBusy[inst.id])"
                @click="startMiniMaxCodeLogin(inst)"
              >
                <AppIcon name="plus" :size="13" />
                <span>{{ mmAuthBusy[inst.id] ? '发起中…' : '新增授权账号' }}</span>
              </button>
            </div>
          </div>

          <template v-if="inst.minimax_code_auth?.logins?.length">
            <div
              v-for="login in inst.minimax_code_auth.logins"
              :key="login.id"
              class="pool-subcard"
            >
              <template v-if="login.status === 'pending'">
                <p class="small">
                  请在浏览器打开 MiniMax 官方授权页面并确认以下授权码，完成后自动加入账号池：
                </p>
                <div class="row" style="gap: 8px; flex-wrap: wrap; align-items: center">
                  <a
                    v-if="login.verification_url"
                    :href="login.verification_url"
                    target="_blank"
                    rel="noopener noreferrer"
                    class="btn ghost sm"
                  >
                    <AppIcon name="external" :size="13" />
                    <span>打开 MiniMax 授权页</span>
                  </a>
                  <span v-if="login.user_code" class="row" style="gap: 4px">
                    <code style="font-size: 14px; font-weight: 600; letter-spacing: 0.08em">
                      {{ login.user_code }}
                    </code>
                    <CopyButton :text="login.user_code" label="复制授权码" />
                  </span>
                  <button
                    type="button"
                    class="ghost danger sm"
                    :disabled="Boolean(mmAuthBusy[inst.id])"
                    @click="cancelMiniMaxCodeLogin(inst, login.id)"
                  >
                    <span>取消登录</span>
                  </button>
                </div>
              </template>
              <p v-else class="small status-bad">{{ login.error || '登录失败' }}</p>
            </div>
          </template>

          <div v-if="(inst.minimax_code_auth?.accounts.length ?? 0) > 0" class="pool-account-list">
            <div
              v-for="acct in inst.minimax_code_auth?.accounts ?? []"
              :key="acct.id"
              class="pool-account-card"
            >
              <div class="row space-between" style="gap: 8px; flex-wrap: wrap">
                <div class="row" style="gap: 6px; flex-wrap: wrap">
                  <strong class="small">{{
                    acct.name || acct.email || acct.user_id || acct.id
                  }}</strong>
                  <span v-if="acct.plan_tier" class="badge accent">{{ acct.plan_tier }}</span>
                  <span v-else-if="acct.has_token_plan === false" class="badge off">Free</span>
                  <span class="badge" :class="acct.session_dead ? 'danger' : 'ok'">
                    {{ acct.session_dead ? '已过期' : '已登录' }}
                  </span>
                </div>
                <div class="row" style="gap: 6px">
                  <button
                    type="button"
                    class="ghost sm"
                    :disabled="Boolean(mmChecking[inst.id])"
                    @click="checkinMiniMaxCodeAccount(inst, acct.id)"
                  >
                    <span>签到</span>
                  </button>
                  <button
                    type="button"
                    class="ghost sm"
                    :disabled="Boolean(mmAuthBusy[inst.id])"
                    @click="refreshMiniMaxCodeAccount(inst, acct.id)"
                  >
                    <span>刷新</span>
                  </button>
                  <button
                    type="button"
                    class="ghost danger sm"
                    :disabled="Boolean(mmAuthBusy[inst.id])"
                    @click="
                      removeMiniMaxCodeAccount(
                        inst,
                        acct.id,
                        acct.name || acct.email || acct.user_id || acct.id,
                      )
                    "
                  >
                    <span>退出</span>
                  </button>
                </div>
              </div>

              <div class="pool-account-meta">
                <span v-if="acct.expires_at">有效期至 {{ formatTime(acct.expires_at) }}</span>
                <span v-if="acct.last_checkin_date">· 已签到 {{ acct.last_checkin_date }}</span>
                <span v-if="acct.proxy_url">
                  · 代理 <code>{{ acct.proxy_url }}</code>
                </span>
              </div>

              <div v-if="acct.credits" class="quota-row">
                <span class="quota-label">积分</span>
                <span class="quota-track">
                  <span
                    class="quota-fill"
                    :class="quotaLevel(acct.credits.UsedPct)"
                    :style="{ width: quotaWidth(acct.credits.UsedPct) }"
                  />
                </span>
                <span class="quota-value">
                  余额 {{ acct.credits.Balance }}
                  <span class="muted">
                    · 已用 {{ formatNumber(acct.credits.Used) }}/{{
                      formatNumber(acct.credits.Total)
                    }}
                    （{{ quotaPercent(acct.credits.UsedPct) }}）
                  </span>
                </span>
              </div>

              <p v-if="acct.error" class="small status-bad">{{ acct.error }}</p>
            </div>
          </div>

          <p
            v-else-if="
              !inst.minimax_code_auth?.logins?.length && inst.minimax_code_auth?.has_legacy_key
            "
            class="field-hint"
          >
            当前仍使用旧版手动 Token；建议点击右上角「新增授权账号」切换为官方授权登录。
          </p>
          <p v-else-if="!inst.minimax_code_auth?.logins?.length" class="field-hint">
            暂无已登录账号，请点击右上角「新增授权账号」完成 MiniMax 官方设备授权登录。
          </p>

          <p v-if="inst.minimax_code_auth?.error" class="small status-bad">
            {{ inst.minimax_code_auth.error }}
          </p>
        </div>

        <div v-if="isWorkBuddyInstance(inst)" class="pool-panel">
          <div class="pool-panel-head">
            <div class="row" style="gap: 8px; flex-wrap: wrap">
              <span class="pool-panel-title">WorkBuddy 账号池与风控</span>
              <span class="badge" :class="wbStatusClass(inst.workbuddy_auth?.status)">
                {{
                  inst.workbuddy_auth?.accounts.length
                    ? `${inst.workbuddy_auth.accounts.length} 个账号`
                    : wbStatusLabel(inst.workbuddy_auth?.status)
                }}
              </span>
            </div>
            <div class="row" style="gap: 6px; flex-wrap: wrap">
              <button
                v-if="(inst.workbuddy_auth?.accounts.length ?? 0) > 0"
                type="button"
                class="ghost sm"
                :disabled="Boolean(wbBusy[inst.id])"
                @click="refreshWorkBuddyToken(inst)"
              >
                <AppIcon name="refresh" :size="13" />
                <span>刷新全部</span>
              </button>
              <button
                type="button"
                class="primary sm"
                :disabled="Boolean(wbStarting[inst.id])"
                @click="startWorkBuddyLogin(inst)"
              >
                <AppIcon name="plus" :size="13" />
                <span>{{ wbStarting[inst.id] ? '发起中…' : '发起浏览器登录' }}</span>
              </button>
            </div>
          </div>

          <div v-if="inst.workbuddy_auth?.device_token" class="pool-subcard">
            <div class="row space-between" style="gap: 8px; flex-wrap: wrap">
              <span class="small">
                <span
                  class="badge"
                  :class="wbDeviceTokenStatusClass(inst.workbuddy_auth.device_token)"
                >
                  {{ wbDeviceTokenStatusLabel(inst.workbuddy_auth.device_token) }}
                </span>
                <span class="muted">
                  · 来源 {{ wbDeviceTokenSourceLabel(inst.workbuddy_auth.device_token.source) }}
                </span>
                <span v-if="inst.workbuddy_auth.device_token.token_prefix" class="muted">
                  · <code>{{ inst.workbuddy_auth.device_token.token_prefix }}</code> （{{
                    inst.workbuddy_auth.device_token.token_len ?? 0
                  }}
                  B）
                </span>
                <span
                  v-if="inst.workbuddy_auth.device_token.bootstrap.managed_sdk?.installed"
                  class="muted"
                >
                  · SDK
                  {{ inst.workbuddy_auth.device_token.bootstrap.managed_sdk.workbuddy_version }}
                </span>
                <span
                  v-if="isBootstrapActive(inst.workbuddy_auth.device_token.bootstrap.state)"
                  class="muted"
                >
                  · {{ inst.workbuddy_auth.device_token.bootstrap.message }}
                </span>
                <span
                  v-else-if="
                    inst.workbuddy_auth.device_token.bootstrap.state === 'error' &&
                    inst.workbuddy_auth.device_token.bootstrap.error
                  "
                  class="status-bad"
                >
                  · {{ inst.workbuddy_auth.device_token.bootstrap.error }}
                </span>
                <span
                  v-else-if="inst.workbuddy_auth.device_token.sdk?.last_error"
                  class="status-bad"
                >
                  · SDK: {{ inst.workbuddy_auth.device_token.sdk.last_error }}
                </span>
                <span
                  v-else-if="inst.workbuddy_auth.device_token.feeder?.last_error"
                  class="status-bad"
                >
                  · Feeder: {{ inst.workbuddy_auth.device_token.feeder.last_error }}
                </span>
              </span>
              <div class="row" style="gap: 6px">
                <button
                  v-if="
                    inst.workbuddy_auth.device_token.bootstrap.supported &&
                    !inst.workbuddy_auth.device_token.bootstrap.managed_sdk?.installed
                  "
                  type="button"
                  class="primary sm"
                  :disabled="
                    Boolean(wbDeviceTokenBusy[inst.id]) ||
                    isBootstrapActive(inst.workbuddy_auth.device_token.bootstrap.state)
                  "
                  @click="bootstrapWorkBuddySDK(inst, false)"
                >
                  <span>
                    {{
                      isBootstrapActive(inst.workbuddy_auth.device_token.bootstrap.state)
                        ? '下载中…'
                        : '一键下载并启用官方 SDK'
                    }}
                  </span>
                </button>
                <button
                  v-if="
                    inst.workbuddy_auth.device_token.config.sdk_enabled ||
                    inst.workbuddy_auth.device_token.config.feeder_url
                  "
                  type="button"
                  class="ghost sm"
                  :disabled="Boolean(wbDeviceTokenBusy[inst.id])"
                  @click="refreshWorkBuddyDeviceToken(inst)"
                >
                  <AppIcon name="refresh" :size="13" />
                  <span>刷新风控令牌</span>
                </button>
                <button type="button" class="ghost sm" @click="openWorkBuddyDeviceTokenModal(inst)">
                  <span>风控配置</span>
                </button>
              </div>
            </div>
            <p v-if="!inst.workbuddy_auth.device_token.ready" class="field-hint">
              建议先下载并启用官方 SDK 或配置风控令牌，再发起扫码登录（已吊销会话需携带真实
              X-Device-Token 重登）。
            </p>
          </div>

          <div class="pool-subcard">
            <div class="row" style="gap: 8px; flex-wrap: wrap; align-items: center">
              <label :for="`wb-login-proxy-${inst.id}`" class="small muted"
                >新登录代理（可选）</label
              >
              <input
                :id="`wb-login-proxy-${inst.id}`"
                v-model="wbLoginProxy[inst.id]"
                type="text"
                style="flex: 1; min-width: 200px"
                placeholder="http://mihomo:7901（留空则继承接入点代理）"
              />
              <button
                type="button"
                class="ghost sm"
                :disabled="Boolean(wbStarting[inst.id])"
                @click="startWorkBuddyLogin(inst)"
              >
                <AppIcon name="lock" :size="13" />
                <span>{{ wbStarting[inst.id] ? '发起中…' : '按此代理登录' }}</span>
              </button>
            </div>
          </div>

          <div v-if="inst.workbuddy_auth?.logins?.length" class="pool-subcard">
            <div class="row space-between">
              <span class="small">等待完成的登录（可同时登录多个账号）</span>
              <button type="button" class="ghost sm" @click="clearWorkBuddyLogins(inst)">
                <AppIcon name="close" :size="13" />
                <span>取消全部</span>
              </button>
            </div>
            <div
              v-for="login in inst.workbuddy_auth?.logins ?? []"
              :key="login.login_id"
              class="row"
              style="gap: 8px; flex-wrap: wrap; align-items: center"
            >
              <template v-if="login.status === 'pending'">
                <a
                  v-if="isTrustedWorkBuddyAuthUrl(login.auth_url)"
                  class="btn ghost sm"
                  :href="login.auth_url"
                  target="_blank"
                  rel="noreferrer"
                >
                  <AppIcon name="external" :size="13" />
                  <span>打开 WorkBuddy 登录页</span>
                </a>
                <span v-if="login.proxy_url" class="badge">代理 {{ login.proxy_url }}</span>
                <span v-if="login.expires_at" class="small muted">
                  有效期至 {{ formatTime(login.expires_at) }}
                </span>
                <button
                  type="button"
                  class="ghost sm"
                  @click="cancelWorkBuddyLogin(inst, login.login_id)"
                >
                  <AppIcon name="close" :size="13" />
                  <span>取消</span>
                </button>
              </template>
              <template v-else>
                <span class="small status-bad">{{ login.error || '登录失败' }}</span>
                <button
                  type="button"
                  class="ghost sm"
                  @click="cancelWorkBuddyLogin(inst, login.login_id)"
                >
                  <AppIcon name="close" :size="13" />
                  <span>移除</span>
                </button>
              </template>
            </div>
          </div>

          <div v-if="(inst.workbuddy_auth?.accounts.length ?? 0) > 0" class="pool-account-list">
            <div
              v-for="account in inst.workbuddy_auth?.accounts ?? []"
              :key="account.uid"
              class="pool-account-card"
            >
              <div class="row space-between" style="gap: 8px; flex-wrap: wrap">
                <div class="row" style="gap: 6px; flex-wrap: wrap">
                  <strong class="small">{{ account.nickname || account.uid }}</strong>
                  <span
                    v-if="account.session_dead"
                    class="badge danger"
                    :title="workBuddyDeadTitle(account)"
                  >
                    会话失效
                  </span>
                  <span v-else-if="account.expired" class="badge danger">令牌已过期</span>
                  <span v-else class="badge ok">正常</span>
                  <span
                    v-if="account.credits"
                    class="badge"
                    :class="account.credits.unlimited ? 'ok' : 'accent'"
                    :title="workBuddyCreditsTitle(account.credits)"
                  >
                    {{ formatWorkBuddyCredits(account.credits) }}
                  </span>
                  <span
                    v-if="account.travel_status"
                    class="badge"
                    :class="
                      account.travel_status.state === 'traveling'
                        ? 'accent'
                        : account.travel_status.state === 'arrived'
                          ? 'ok'
                          : 'off'
                    "
                    :title="workBuddyTravelTitle(account.travel_status)"
                  >
                    {{ workBuddyTravelLabel(account.travel_status) }}
                  </span>
                </div>
                <div class="row" style="gap: 6px">
                  <button
                    type="button"
                    class="ghost sm"
                    :disabled="Boolean(wbBusy[inst.id])"
                    @click="openWorkBuddyAccountDeviceToken(inst, account)"
                  >
                    <span>风控</span>
                  </button>
                  <button
                    type="button"
                    class="ghost sm"
                    :disabled="Boolean(wbBusy[inst.id])"
                    @click="openWorkBuddyAccountProxy(inst, account)"
                  >
                    <span>代理</span>
                  </button>
                  <button
                    type="button"
                    class="ghost danger sm"
                    :disabled="Boolean(wbBusy[inst.id])"
                    @click="logoutWorkBuddyAccount(inst, account.uid)"
                  >
                    <span>退出</span>
                  </button>
                </div>
              </div>

              <div class="pool-account-meta">
                <span v-if="account.nickname && account.uid">UID {{ account.uid }}</span>
                <span v-if="account.device_id">
                  · 指纹 <code>{{ shortDeviceID(account.device_id) }}</code>
                </span>
                <span v-if="account.proxy_url">
                  · 代理 <code>{{ account.proxy_url }}</code>
                </span>
                <span
                  v-if="account.device_token_profile"
                  class="badge"
                  :class="account.device_token_ready ? 'ok' : 'danger'"
                >
                  Profile {{ account.device_token_profile }}
                </span>
                <span v-else-if="account.device_token_source === 'push_account'" class="badge ok">
                  按号风控令牌
                </span>
                <span
                  v-else-if="account.device_token_ready && account.device_token_stale"
                  class="badge warn"
                >
                  风控令牌陈旧
                </span>
                <template v-if="account.checkin_status">
                  <span v-if="!account.checkin_status.active">· 签到活动未开启</span>
                  <template v-else>
                    <span>· 连签 {{ account.checkin_status.streak_days }} 天</span>
                    <span
                      class="badge"
                      :class="account.checkin_status.today_checked_in ? 'ok' : 'off'"
                    >
                      {{ account.checkin_status.today_checked_in ? '今日已签' : '今日未签' }}
                    </span>
                    <span v-if="account.checkin_status.today_credit > 0">
                      今日 +{{ account.checkin_status.today_credit }}
                    </span>
                    <span v-else-if="account.checkin_status.daily_credit > 0">
                      每日 +{{ account.checkin_status.daily_credit }}
                    </span>
                    <span :title="workBuddyCheckinTitle(account.checkin_status)">
                      · 累计 {{ account.checkin_status.cumulative_days }} 天
                    </span>
                  </template>
                </template>
                <span v-else-if="account.last_checkin_date">
                  · 已签到 {{ account.last_checkin_date }}
                </span>
                <span v-if="!account.session_dead && !account.expired && account.expires_at">
                  · 有效至 {{ formatTime(account.expires_at) }}
                </span>
              </div>

              <div
                v-if="
                  wbProxyEditor &&
                  wbProxyEditor.instanceId === inst.id &&
                  wbProxyEditor.uid === account.uid
                "
                class="row"
                style="gap: 8px; flex-wrap: wrap; align-items: center; margin-top: 2px"
              >
                <label :for="`wb-proxy-${inst.id}-${account.uid}`" class="small muted">
                  独立代理
                </label>
                <input
                  :id="`wb-proxy-${inst.id}-${account.uid}`"
                  v-model="wbProxyEditor.value"
                  type="text"
                  style="flex: 1; min-width: 200px"
                  :placeholder="
                    wbProxyEditor.hasAuth
                      ? '已配置含密码代理；输入新地址覆盖或点「清除」'
                      : 'http://mihomo:7901 或 socks5://...（留空继承接入点代理）'
                  "
                />
                <button
                  type="button"
                  class="primary sm"
                  :disabled="Boolean(wbBusy[inst.id])"
                  @click="saveWorkBuddyAccountProxy(inst, false)"
                >
                  <span>保存代理</span>
                </button>
                <button
                  v-if="account.proxy_url"
                  type="button"
                  class="ghost sm"
                  :disabled="Boolean(wbBusy[inst.id])"
                  @click="saveWorkBuddyAccountProxy(inst, true)"
                >
                  <span>清除</span>
                </button>
                <button type="button" class="ghost sm" @click="closeWorkBuddyAccountProxy">
                  <span>取消</span>
                </button>
              </div>

              <div
                v-if="
                  wbDeviceTokenAccountEditor &&
                  wbDeviceTokenAccountEditor.instanceId === inst.id &&
                  wbDeviceTokenAccountEditor.uid === account.uid
                "
                class="stack"
                style="
                  gap: 6px;
                  padding: 8px 10px;
                  border-radius: 6px;
                  background: var(--bg-elevated);
                "
              >
                <div class="row" style="gap: 8px; flex-wrap: wrap; align-items: center">
                  <label :for="`wb-profile-${inst.id}-${account.uid}`" class="small muted">
                    专属 Profile（可选）
                  </label>
                  <input
                    :id="`wb-profile-${inst.id}-${account.uid}`"
                    v-model="wbDeviceTokenAccountEditor.profile"
                    type="text"
                    style="flex: 1; min-width: 180px"
                    placeholder="如 acct-1（留空共享实例风控令牌；配置后严格独立不回退）"
                  />
                  <button
                    type="button"
                    class="primary sm"
                    :disabled="Boolean(wbBusy[inst.id])"
                    @click="saveWorkBuddyAccountProfile(inst, false)"
                  >
                    <span>保存 Profile</span>
                  </button>
                  <button
                    v-if="account.device_token_profile"
                    type="button"
                    class="ghost sm"
                    :disabled="Boolean(wbBusy[inst.id])"
                    @click="saveWorkBuddyAccountProfile(inst, true)"
                  >
                    <span>清除 Profile</span>
                  </button>
                </div>
                <div class="row" style="gap: 8px; flex-wrap: wrap; align-items: center">
                  <label :for="`wb-acct-dt-${inst.id}-${account.uid}`" class="small muted">
                    单号推送令牌
                  </label>
                  <input
                    :id="`wb-acct-dt-${inst.id}-${account.uid}`"
                    v-model="wbDeviceTokenAccountEditor.token"
                    type="password"
                    autocomplete="off"
                    style="flex: 1; min-width: 180px"
                    placeholder="v3:...（仅驻内存，优先级最高）"
                  />
                  <button
                    type="button"
                    class="ghost sm"
                    :disabled="Boolean(wbBusy[inst.id])"
                    @click="pushWorkBuddyAccountDeviceToken(inst)"
                  >
                    <span>推送</span>
                  </button>
                  <button
                    v-if="account.device_token_source === 'push_account'"
                    type="button"
                    class="ghost sm"
                    :disabled="Boolean(wbBusy[inst.id])"
                    @click="clearWorkBuddyAccountDeviceToken(inst, account.uid)"
                  >
                    <span>清除推送</span>
                  </button>
                  <button type="button" class="ghost sm" @click="closeWorkBuddyAccountDeviceToken">
                    <span>关闭</span>
                  </button>
                </div>
              </div>
            </div>

            <div class="row" style="justify-content: flex-end">
              <button
                type="button"
                class="ghost danger sm"
                :disabled="Boolean(wbBusy[inst.id])"
                @click="logoutWorkBuddy(inst)"
              >
                <AppIcon name="logout" :size="13" />
                <span>退出全部账号</span>
              </button>
            </div>
          </div>

          <p v-if="wbErrors[inst.id]" class="small status-bad">{{ wbErrors[inst.id] }}</p>
          <p v-if="inst.workbuddy_auth?.error" class="small status-bad">
            {{ inst.workbuddy_auth.error }}
          </p>
          <p
            v-if="
              (inst.workbuddy_auth?.accounts.length ?? 0) === 0 &&
              !inst.workbuddy_auth?.logins?.length
            "
            class="field-hint"
          >
            尚未登录。点击右上角「发起浏览器登录」获取授权链接；可重复发起以同时登录多个账号。
          </p>
        </div>
      </template>
    </AccountPoolDrawer>

    <BaseModal
      v-if="magpieWebOpen"
      :title="`Magpie · ${magpieWebOpen.name}`"
      full
      fullscreen
      @close="magpieWebOpen = null"
    >
      <!-- 管理页面与控制台同源，必须保留同源才能携带会话；网关已注入 magpie 的登录 Key。 -->
      <iframe
        class="magpie-web-frame"
        :src="magpieWebSrc(magpieWebOpen)"
        :title="`magpie ${magpieWebOpen.name}`"
        allow="fullscreen"
        allowfullscreen
      />
      <template #footer>
        <p class="field-hint">
          管理页面由网关代理并使用已保存的 Key 登录，仅在控制台内可见，不对外公开。
        </p>
      </template>
    </BaseModal>

    <BaseModal
      v-if="editing"
      :title="editing.id === null ? '新增上游接入点' : '编辑上游接入点'"
      wide
      @close="closeModal"
    >
      <form id="instance-form" class="stack edit-form-stack" @submit.prevent="save">
        <!-- 1. 来源与内置预设 -->
        <div class="form-section edit-card">
          <div class="edit-card-head">
            <span class="form-section-title">端点来源</span>
            <div v-if="editing.id === null" class="segmented" role="group" aria-label="端点来源">
              <button
                type="button"
                :class="{ active: editing.mode === 'builtin' }"
                :disabled="!presets.length"
                @click="setMode('builtin')"
              >
                内置端点预设
              </button>
              <button
                type="button"
                :class="{ active: editing.mode === 'custom' }"
                @click="setMode('custom')"
              >
                自定义端点
              </button>
            </div>
            <span v-else class="badge" :class="{ builtin: editing.mode === 'builtin' }">
              {{ editing.mode === 'builtin' ? '内置预设 · 不可切换' : '自定义端点 · 不可切换' }}
            </span>
          </div>

          <template v-if="editing.mode === 'builtin'">
            <!-- 新建模式：视觉卡片网格选择厂商 -->
            <div
              v-if="editing.id === null"
              class="preset-grid"
              role="radiogroup"
              aria-label="内置端点预设"
            >
              <button
                v-for="preset in presets"
                :key="preset.id"
                type="button"
                role="radio"
                class="preset-card"
                :class="{ active: editing.preset === preset.id }"
                :aria-checked="editing.preset === preset.id"
                @click="choosePreset(preset.id)"
              >
                <div class="preset-card-top">
                  <span class="preset-card-name">{{ presetLabel(preset) }}</span>
                  <span
                    v-if="editing.preset === preset.id"
                    class="preset-card-check"
                    aria-hidden="true"
                  >
                    <AppIcon name="check" :size="13" />
                  </span>
                </div>
                <span class="badge preset-card-badge">
                  {{ preset.self_hosted ? '自托管 · API Key' : '账号池' }}
                </span>
              </button>
            </div>

            <!-- 编辑模式：紧凑只读来源摘要卡片 -->
            <div v-else-if="selectedPreset" class="preset-summary-bar">
              <div class="row" style="gap: 8px; flex-wrap: wrap">
                <strong class="small">{{ presetLabel(selectedPreset) }}</strong>
                <span class="badge" :class="selectedPreset.self_hosted ? '' : 'accent'">
                  {{ selectedPreset.self_hosted ? '自托管 · API Key' : '账号池' }}
                </span>
              </div>
              <span class="field-hint">创建后不可更改预设类型</span>
            </div>

            <div v-if="!isSelfHostedPreset && builtinEndpoints.length" class="preset-endpoint-bar">
              <div v-for="ep in builtinEndpoints" :key="ep.protocol" class="endpoint-line">
                <span class="badge" :class="ep.protocol">{{ ep.protocol }}</span>
                <code class="endpoint-url">{{ ep.base_url }}</code>
              </div>
            </div>
            <p v-else-if="selectedPreset?.self_hosted" class="field-hint">
              自托管网关：下方默认地址只是初始值，请按实际部署修改（容器内
              <code>127.0.0.1</code> 指向容器自身，不是宿主机）。
            </p>
          </template>
          <p v-else class="field-hint">
            适用于任意兼容 OpenAI 或 Anthropic 协议的上游接口，在下方填写 Base URL 与 API Key。
          </p>
        </div>

        <!-- 2. 基础信息与凭证 -->
        <div class="form-section edit-card">
          <div class="edit-card-head">
            <span class="form-section-title">基础信息与凭证</span>
            <span class="badge" :class="isAccountPoolPreset ? 'accent' : 'off'">
              {{ isAccountPoolPreset ? '账号池授权' : 'API Key 鉴权' }}
            </span>
          </div>
          <div class="form-grid">
            <div class="field">
              <label for="instance-name">接入点名称</label>
              <input id="instance-name" v-model="editing.name" placeholder="例如 minimax" />
            </div>

            <div v-if="!isAccountPoolPreset" class="field">
              <label for="instance-api-key">
                上游 API Key
                <span v-if="editing.id !== null && editing.keyHint" class="muted">
                  （留空保留 {{ editing.keyHint }}）
                </span>
              </label>
              <div class="input-wrap">
                <input
                  id="instance-api-key"
                  v-model="editing.apiKey"
                  :type="showApiKey ? 'text' : 'password'"
                  autocomplete="off"
                  :placeholder="editing.id === null ? 'sk-...' : '留空则保持不变'"
                />
                <span class="input-suffix">
                  <button
                    type="button"
                    class="icon-btn"
                    :aria-label="showApiKey ? '隐藏 API Key' : '显示 API Key'"
                    @click="showApiKey = !showApiKey"
                  >
                    <AppIcon :name="showApiKey ? 'eye-off' : 'eye'" :size="15" />
                  </button>
                </span>
              </div>
            </div>
            <div v-else class="auth-info-card">
              <AppIcon name="lock" :size="15" />
              <div class="stack" style="gap: 2px">
                <strong class="small">账号池认证模式</strong>
                <p class="field-hint">{{ accountPoolAuthHint }}</p>
              </div>
            </div>
          </div>
        </div>

        <!-- 2b. 自动化任务开关组（合并原先 6 份重复 checkbox-card） -->
        <div v-if="presetCheckinMeta || isWorkBuddyPreset" class="form-section edit-card">
          <div class="edit-card-head">
            <span class="form-section-title">自动化任务</span>
          </div>
          <div class="toggle-group">
            <div v-if="presetCheckinMeta" class="toggle-row">
              <div class="toggle-text">
                <label for="instance-auto-checkin" class="toggle-label">
                  {{ presetCheckinMeta.label }}
                </label>
                <p class="field-hint">{{ presetCheckinMeta.hint }}</p>
              </div>
              <label class="switch">
                <input id="instance-auto-checkin" v-model="autoCheckinEnabled" type="checkbox" />
                <span class="switch-track" aria-hidden="true" />
              </label>
            </div>
            <div v-if="isWorkBuddyPreset" class="toggle-row">
              <div class="toggle-text">
                <label for="instance-wb-auto-travel" class="toggle-label">自动派猫猫旅行</label>
                <p class="field-hint">
                  空闲且今日未达出行上限时自动出发，返航后自动领取积分奖励（每 5 分钟检查一次）。
                </p>
              </div>
              <label class="switch">
                <input
                  id="instance-wb-auto-travel"
                  v-model="editing.workBuddyAutoTravel"
                  type="checkbox"
                />
                <span class="switch-track" aria-hidden="true" />
              </label>
            </div>
          </div>
        </div>

        <!-- 3. 自定义端点 / 自托管端点配置 -->
        <div v-if="editing.mode === 'custom' || isSelfHostedPreset" class="form-section edit-card">
          <div class="edit-card-head">
            <span class="form-section-title">
              {{ isSelfHostedPreset ? '自托管端点地址' : '自定义协议端点' }}
            </span>
            <button
              type="button"
              class="ghost sm"
              :disabled="editing.endpoints.length >= 2"
              @click="addEndpoint(editing)"
            >
              <AppIcon name="plus" :size="13" />
              <span>添加端点</span>
            </button>
          </div>
          <p v-if="isSelfHostedPreset" class="field-hint">
            填写 llmgw 能访问到的 magpie 地址：OpenAI 协议以
            <code>/v1</code> 结尾，Anthropic 协议不带
            <code>/v1</code>。同一接入点下每种协议仅支持一个地址。
          </p>
          <p v-else class="field-hint">至少配置一个端点，同一接入点下每种协议仅支持一个地址。</p>

          <div v-for="(row, index) in editing.endpoints" :key="index" class="row">
            <label class="visually-hidden" :for="`instance-endpoint-protocol-${index}`">协议</label>
            <select
              :id="`instance-endpoint-protocol-${index}`"
              v-model="row.protocol"
              style="width: 132px"
            >
              <option value="openai">openai</option>
              <option value="anthropic">anthropic</option>
            </select>
            <label class="visually-hidden" :for="`instance-endpoint-base-${index}`">
              Base URL
            </label>
            <input
              :id="`instance-endpoint-base-${index}`"
              v-model="row.base_url"
              style="flex: 1"
              placeholder="https://api.example.com/v1"
            />
            <button
              type="button"
              class="ghost danger sm"
              :disabled="editing.endpoints.length <= 1"
              @click="removeEndpoint(editing, index)"
            >
              删除
            </button>
          </div>

          <div class="checkbox-card" :class="{ 'danger-active': editing.allowPrivateUpstream }">
            <input
              id="instance-allow-private"
              v-model="editing.allowPrivateUpstream"
              type="checkbox"
            />
            <div class="stack" style="gap: 4px">
              <label for="instance-allow-private" style="font-weight: 600; cursor: pointer">
                允许指向内网 / 本机地址
              </label>
              <p class="field-hint">
                <template v-if="isSelfHostedPreset">
                  自托管网关通常在本机或内网，已默认勾选；请确认该地址可信。
                </template>
                <template v-else>
                  默认拒绝 loopback、内网网段与云元数据地址（169.254.169.254）。仅在本地 mock
                  或可信内网服务时勾选。
                </template>
              </p>
            </div>
          </div>
        </div>

        <!-- 3b. Magpie 管理页面（从高级折叠区提级为独立专属区域） -->
        <div v-if="isMagpiePreset" class="form-section edit-card">
          <div class="edit-card-head">
            <span class="form-section-title">Magpie 管理页面（可选）</span>
            <span class="badge">控制台内嵌代理</span>
          </div>
          <div class="form-grid">
            <div class="field">
              <label for="instance-magpie-web-url">管理页面地址</label>
              <input
                id="instance-magpie-web-url"
                v-model="editing.magpieWebUrl"
                type="text"
                autocomplete="off"
                placeholder="例如 http://magpie:3430"
              />
            </div>
            <div class="field">
              <label for="instance-magpie-web-key">
                管理页面 Key
                <span v-if="editing.magpieWebKeyHint" class="muted">
                  （当前 {{ editing.magpieWebKeyHint }}，留空保持不变）
                </span>
              </label>
              <input
                id="instance-magpie-web-key"
                v-model="editing.magpieWebKey"
                type="password"
                autocomplete="new-password"
                :placeholder="editing.magpieWebKeyHint ? '留空保留已有 Key' : 'MAGPIE_WEB_KEY'"
              />
            </div>
          </div>
          <p class="field-hint">
            填写后，接入点卡片会出现「打开 Magpie」按钮，管理页面由网关代理并在控制台内打开， Key
            只保存在网关，不需要对外公开管理页面地址。
          </p>
        </div>

        <!-- 4. 支持的模型 + 候选查询 -->
        <div class="form-section edit-card">
          <div class="edit-card-head">
            <label v-if="!isWorkBuddyPreset" for="instance-models" class="form-section-title">
              支持的上游模型（每行一个，必填）
            </label>
            <span v-else class="form-section-title">支持的上游模型（点击选择，必填）</span>
            <span class="badge">{{ declaredModelCount }} 个模型</span>
          </div>

          <template v-if="isWorkBuddyPreset">
            <p class="field-hint">
              WorkBuddy 使用官方模型 ID
              与倍率（按倍率升序）；点击模型加入/移出，已声明的模型高亮显示。保存后在卡片上登录账号即可。
            </p>
            <div v-if="workBuddyModelRows.length" class="tag-list">
              <button
                v-for="row in workBuddyModelRows"
                :key="row.model"
                type="button"
                class="chip-btn"
                :class="{ active: isDeclaredWorkBuddyModel(row.model) }"
                :title="`点击添加/移除 ${row.model}`"
                @click="toggleWorkBuddyModel(row.model)"
              >
                <span class="mono">{{ row.model }}</span>
                <span v-if="row.multiplier" class="badge accent">×{{ row.multiplier }}</span>
                <span v-else class="badge off">倍率未知</span>
              </button>
            </div>
          </template>

          <template v-else>
            <textarea
              id="instance-models"
              v-model="editing.modelsText"
              rows="4"
              placeholder="例如 MiniMax-M3.1-Flash"
            />
            <p class="field-hint">
              <template v-if="selectedPreset?.dynamic_models">
                模型名由 magpie 决定，通常是 <code>provider/model</code> 形式；填写 Key
                后从上游拉取（已保存的接入点会复用已存 Key）。
              </template>
              模型页绑定该接入点时，仅允许从这里声明的上游模型名中选择。
            </p>
          </template>

          <div
            v-if="editing.mode === 'builtin'"
            class="stack"
            style="padding-top: 6px; border-top: 1px solid var(--border-subtle)"
          >
            <div class="row space-between">
              <div class="row">
                <button
                  type="button"
                  class="ghost sm"
                  :disabled="
                    candidatesLoading ||
                    (!isWorkBuddyPreset &&
                      !isTraePreset &&
                      !isLoomyPreset &&
                      !isAtomCodePreset &&
                      !isAutoClawPreset &&
                      editing.id === null &&
                      !editing.apiKey.trim())
                  "
                  @click="queryCandidates"
                >
                  <AppIcon name="search" :size="13" />
                  <span>{{ candidatesLoading ? '查询中…' : '从上游拉取可用模型' }}</span>
                </button>
                <button
                  v-if="filteredCandidates.length"
                  type="button"
                  class="ghost sm"
                  @click="addAllCandidates"
                >
                  全部添加（{{ filteredCandidates.length }}）
                </button>
              </div>
              <span
                v-if="
                  editing.id === null &&
                  !editing.apiKey.trim() &&
                  !isWorkBuddyPreset &&
                  !isTraePreset &&
                  !isLoomyPreset &&
                  !isAtomCodePreset &&
                  !isAutoClawPreset
                "
                class="field-hint"
              >
                请先填写上方 API Key
              </span>
              <span v-else-if="isTraePreset && editing.id === null" class="field-hint">
                保存接入点并添加 Trae CN 账号后可拉取上游模型
              </span>
              <span v-else-if="isTraePreset && editing.id !== null" class="field-hint">
                使用 Trae CN 账号池令牌拉取上游模型
              </span>
              <span v-else-if="isLoomyPreset && editing.id === null" class="field-hint">
                保存接入点并完成短信登录后可拉取上游模型
              </span>
              <span v-else-if="isLoomyPreset && editing.id !== null" class="field-hint">
                使用已登录的 Loomy 账号会话拉取上游模型
              </span>
              <span v-else-if="isAtomCodePreset && editing.id === null" class="field-hint">
                保存接入点并登录 AtomCode 账号后可拉取上游模型
              </span>
              <span v-else-if="isAtomCodePreset && editing.id !== null" class="field-hint">
                使用 AtomCode 账号池令牌拉取上游模型
              </span>
              <span v-else-if="isAutoClawPreset && editing.id === null" class="field-hint">
                保存接入点并登录 AutoClaw 账号后可拉取上游模型
              </span>
              <span v-else-if="isAutoClawPreset && editing.id !== null" class="field-hint">
                使用已登录的 AutoClaw 账号令牌拉取上游模型
              </span>
              <span v-else-if="isWorkBuddyPreset && editing.id === null" class="field-hint">
                保存接入点并登录 WorkBuddy 账号后可拉取上游模型
              </span>
              <span v-else-if="isWorkBuddyPreset && editing.id !== null" class="field-hint">
                使用已登录的 WorkBuddy 账号令牌拉取上游模型
              </span>
              <span v-else-if="editing.id !== null && !editing.apiKey.trim()" class="field-hint">
                将复用已保存的 API Key
              </span>
            </div>

            <div v-if="candidates.length" class="input-wrap" style="max-width: 300px">
              <label class="visually-hidden" for="candidate-search">筛选候选模型</label>
              <input
                id="candidate-search"
                v-model="candidateSearch"
                placeholder="筛选上游返回的模型…"
              />
              <span v-if="candidateSearch" class="input-suffix">
                <button
                  type="button"
                  class="icon-btn"
                  aria-label="清空模型筛选"
                  @click="candidateSearch = ''"
                >
                  <AppIcon name="close" :size="13" />
                </button>
              </span>
            </div>

            <p v-if="candidatesWarning" class="field-hint">{{ candidatesWarning }}</p>
            <p v-if="candidatesError" class="error">{{ candidatesError }}</p>

            <div v-if="filteredCandidates.length" class="tag-list">
              <button
                v-for="candidate in filteredCandidates"
                :key="candidate.id"
                type="button"
                class="chip-btn"
                :class="{ active: candidateAdded(candidate.id) }"
                @click="toggleCandidate(candidate.id)"
              >
                <span class="mono">{{ candidate.id }}</span>
                <span
                  v-for="protocol in candidate.protocols ?? []"
                  :key="protocol"
                  class="badge"
                  :class="protocol"
                >
                  {{ protocol }}
                </span>
              </button>
            </div>
          </div>
        </div>

        <!-- 5. 高级容错与代理设置（折叠减负） -->
        <details class="form-collapse" :open="advancedCustomCount > 0">
          <summary>
            <span>高级容错与代理设置</span>
            <span class="badge" :class="advancedCustomCount > 0 ? 'accent' : 'off'">
              {{ advancedCustomCount > 0 ? `已自定义 ${advancedCustomCount} 项` : '使用默认配置' }}
            </span>
          </summary>
          <div class="collapse-body">
            <div class="form-grid">
              <div class="field">
                <label for="instance-max-fails">熔断阈值（连续失败次数）</label>
                <input
                  id="instance-max-fails"
                  v-model="editing.maxFails"
                  type="text"
                  inputmode="numeric"
                  placeholder="0 表示用默认 3"
                />
              </div>
              <div class="field">
                <label for="instance-cooldown">冷却时间（秒）</label>
                <input
                  id="instance-cooldown"
                  v-model="editing.cooldownSecs"
                  type="text"
                  inputmode="numeric"
                  placeholder="0 表示用默认 30"
                />
              </div>
              <div class="field">
                <label for="instance-timeout">请求超时（秒）</label>
                <input
                  id="instance-timeout"
                  v-model="editing.timeoutSecs"
                  type="text"
                  inputmode="numeric"
                  placeholder="0 表示用全局默认"
                />
              </div>
              <div class="field">
                <label for="instance-failover-statuses">额外可切换状态码（可选）</label>
                <input
                  id="instance-failover-statuses"
                  v-model="editing.failoverStatuses"
                  type="text"
                  placeholder="例如 402, 400"
                />
                <p class="field-hint">
                  429 与 5xx 始终切换；这里仅追加厂商特有状态码（如 402 套餐耗尽）。
                </p>
              </div>
              <div v-if="editing.mode === 'custom'" class="field span-2">
                <label for="instance-session-header">会话粘性请求头（可选）</label>
                <input
                  id="instance-session-header"
                  v-model="editing.sessionHeader"
                  type="text"
                  placeholder="例如 X-Mavis-Session-Id"
                />
                <p class="field-hint">
                  客户端未携带该头时，网关按「系统提示 + 首条用户消息」派生稳定值以提升 Prompt
                  缓存命中率。
                </p>
              </div>
              <div class="field span-2">
                <label for="instance-proxy-url">
                  网络代理（可选）
                  <span v-if="editing.proxyHasAuth && editing.proxyUrlHint" class="muted">
                    （当前 {{ editing.proxyUrlHint }}，留空保持不变）
                  </span>
                </label>
                <input
                  id="instance-proxy-url"
                  v-model="editing.proxyUrl"
                  type="text"
                  autocomplete="off"
                  :disabled="editing.proxyHasAuth && editing.clearProxy"
                  :placeholder="
                    editing.proxyHasAuth
                      ? '留空保留原有代理，填写新地址则覆盖'
                      : '例如 http://127.0.0.1:7890 或 socks5://user:pass@127.0.0.1:1080'
                  "
                />
                <p class="field-hint">
                  支持 http / https / socks5 /
                  socks5h，作用于推理转发、套餐额度查询与模型拉取；留空则沿用进程环境变量或直连。
                </p>
                <div v-if="editing.proxyHasAuth" class="row" style="margin-top: 6px; gap: 6px">
                  <input id="instance-clear-proxy" v-model="editing.clearProxy" type="checkbox" />
                  <label for="instance-clear-proxy" class="small" style="cursor: pointer">
                    清除已有代理配置
                  </label>
                </div>
              </div>
            </div>
          </div>
        </details>
        <div v-if="draftTestResult || draftTestError" class="quota-box">
          <span class="quota-title">连通性测试结果</span>
          <p v-if="draftTestError" class="small status-bad">{{ draftTestError }}</p>
          <div
            v-for="ep in draftTestResult?.endpoints ?? []"
            :key="`${ep.protocol}:${ep.base_url}`"
            class="row small"
            style="flex-wrap: wrap; gap: 8px"
          >
            <span class="badge" :class="ep.protocol">{{ ep.protocol }}</span>
            <span class="badge" :class="testStatusClass(ep.status)">
              {{ testStatusLabel(ep.status) }}
            </span>
            <span class="mono muted">{{ formatMs(ep.latency_ms) }}</span>
            <span>{{ ep.message }}</span>
          </div>
        </div>
      </form>

      <template #footer>
        <p v-if="error" class="error">{{ error }}</p>
        <div class="row space-between">
          <button type="button" class="ghost" @click="closeModal">取消</button>
          <div class="row">
            <span v-if="isAccountPoolPreset" class="small muted">保存后可测试账号连通性</span>
            <button v-else type="button" class="ghost" :disabled="draftTesting" @click="testDraft">
              <AppIcon name="activity" :size="14" />
              <span>{{ draftTesting ? '测试中…' : '测试连接' }}</span>
            </button>
            <button type="submit" form="instance-form" class="primary" :disabled="saving">
              {{ saving ? '保存中…' : '保存接入点' }}
            </button>
          </div>
        </div>
      </template>
    </BaseModal>

    <BaseModal
      v-if="wbDeviceTokenModal"
      wide
      :title="`WorkBuddy 风控令牌配置（${wbDeviceTokenModal.instanceName}）`"
      @close="closeWorkBuddyDeviceTokenModal"
    >
      <div class="stack" style="gap: 14px">
        <div class="quota-box">
          <div class="row space-between">
            <span class="quota-title"
              >远程真机推票（推荐：Linux / Docker 网关 + Mac/Win 真机）</span
            >
            <span class="badge" :class="wbDeviceTokenModal.hasPushToken ? 'ok' : 'off'">
              {{ wbDeviceTokenModal.hasPushToken ? '已配置推票密钥' : '未配置密钥' }}
            </span>
          </div>
          <p class="small muted">
            在常开的 macOS / Windows 真机上运行
            <code>llmgw workbuddy-pusher</code>，自动调用官方原生 Turing SDK 定时向本网关推送真实
            <code>X-Device-Token</code>（无需管理员密码，仅限推送本接入点令牌）。
          </p>
          <div class="row" style="gap: 8px; flex-wrap: wrap">
            <button
              type="button"
              class="ghost sm"
              :disabled="wbDeviceTokenModal.pushTokenBusy"
              @click="generateWorkBuddyPushToken"
            >
              <span>{{
                wbDeviceTokenModal.hasPushToken ? '重新生成推票密钥' : '生成推票密钥'
              }}</span>
            </button>
            <button
              v-if="wbDeviceTokenModal.hasPushToken"
              type="button"
              class="ghost danger sm"
              :disabled="wbDeviceTokenModal.pushTokenBusy"
              @click="clearWorkBuddyPushToken"
            >
              <span>清除推票密钥</span>
            </button>
          </div>
          <div
            v-if="wbDeviceTokenModal.generatedPushToken"
            class="stack"
            style="gap: 6px; margin-top: 8px"
          >
            <p class="small status-ok">
              新推票密钥仅展示本次（已加密入库，关闭弹窗后无法再查看明文）：
            </p>
            <div class="row" style="gap: 6px; align-items: center">
              <code class="mono small" style="word-break: break-all">{{
                wbDeviceTokenModal.generatedPushToken
              }}</code>
              <CopyButton
                :text="wbDeviceTokenModal.generatedPushToken"
                icon-only
                toast-message="推票密钥已复制"
              />
            </div>
            <div class="row" style="gap: 6px; align-items: center">
              <code class="mono small" style="word-break: break-all">{{
                workBuddyPusherCommand(
                  wbDeviceTokenModal.instanceId,
                  wbDeviceTokenModal.generatedPushToken,
                )
              }}</code>
              <CopyButton
                :text="
                  workBuddyPusherCommand(
                    wbDeviceTokenModal.instanceId,
                    wbDeviceTokenModal.generatedPushToken,
                  )
                "
                icon-only
                toast-message="启动命令已复制"
              />
            </div>
          </div>
        </div>

        <div class="quota-box">
          <div class="row space-between">
            <span class="quota-title"
              >本机内置官方 Turing SDK（仅原生 macOS / Windows 宿主机）</span
            >
            <span
              v-if="currentDeviceTokenStatus?.bootstrap.managed_sdk?.installed"
              class="badge ok"
            >
              已安装 {{ currentDeviceTokenStatus.bootstrap.managed_sdk.workbuddy_version }}
            </span>
            <span v-else-if="currentDeviceTokenStatus?.bootstrap.supported" class="badge off">
              未下载
            </span>
            <span v-else class="badge off">
              当前宿主机 {{ currentDeviceTokenStatus?.bootstrap.host_os }}/{{
                currentDeviceTokenStatus?.bootstrap.host_arch
              }}
              不支持本机内置 SDK
            </span>
          </div>
          <p v-if="!currentDeviceTokenStatus?.bootstrap.supported" class="small muted">
            Linux 宿主机不提供原生 Turing SDK，且 Wine 虚拟环境令牌会触发上游 12153 吊销；请使用上方
            <strong>远程真机推票</strong>（在 macOS/Windows 真机运行
            <code>llmgw workbuddy-pusher</code>）。
          </p>
          <p
            v-if="currentDeviceTokenStatus?.bootstrap.missing_deps?.length"
            class="small status-bad"
          >
            缺少系统依赖：{{ currentDeviceTokenStatus.bootstrap.missing_deps.join(', ') }}（macOS
            请安装 Xcode Command Line Tools，Windows 请安装 7-Zip）。
          </p>
          <div class="row" style="gap: 8px; align-items: center">
            <input
              id="wb-dt-sdk-enabled"
              v-model="wbDeviceTokenModal.sdkEnabled"
              type="checkbox"
              :disabled="!currentDeviceTokenStatus?.bootstrap.supported"
            />
            <label for="wb-dt-sdk-enabled" class="small" style="cursor: pointer">
              启用本机内置官方 SDK 自动刷新 X-Device-Token（自动下载并校验 SHA-256，仅提取 ~2 MB
              托管至数据目录）
            </label>
          </div>
          <div class="form-grid" style="margin-top: 8px">
            <div class="field">
              <label for="wb-dt-sdk-interval">SDK 刷新间隔（秒，60~600）</label>
              <input
                id="wb-dt-sdk-interval"
                v-model="wbDeviceTokenModal.sdkIntervalSecs"
                type="number"
                min="60"
                max="600"
                :disabled="!currentDeviceTokenStatus?.bootstrap.supported"
              />
            </div>
            <div class="field">
              <label for="wb-dt-platform">X-Client-Platform 请求头</label>
              <select id="wb-dt-platform" v-model="wbDeviceTokenModal.clientPlatform">
                <option value="">自动匹配（推荐：随推送端或本机系统自动对齐）</option>
                <option value="windows">windows</option>
                <option value="macos">macos</option>
              </select>
            </div>
          </div>
          <div
            v-if="currentDeviceTokenStatus?.bootstrap.supported"
            class="row"
            style="margin-top: 6px"
          >
            <button
              type="button"
              class="ghost sm"
              :disabled="
                Boolean(wbDeviceTokenBusy[wbDeviceTokenModal.instanceId]) ||
                isBootstrapActive(currentDeviceTokenStatus?.bootstrap.state)
              "
              @click="rebootstrapCurrentModalSDK"
            >
              <AppIcon name="refresh" :size="13" />
              <span>重新下载更新官方 SDK</span>
            </button>
          </div>
        </div>

        <details class="advanced-section">
          <summary>高级：外部 HTTP Feeder（Linux ARM64 / 多机隔离）与手动推送</summary>
          <div class="stack" style="gap: 12px; margin-top: 10px">
            <div class="form-grid">
              <div class="field span-2">
                <label for="wb-dt-feeder-url">HTTP Feeder 地址（可选，兼容 turing-feeder）</label>
                <input
                  id="wb-dt-feeder-url"
                  v-model="wbDeviceTokenModal.feederUrl"
                  type="text"
                  autocomplete="off"
                  placeholder="例如 http://turing-feeder:18790（留空关闭）"
                />
              </div>
              <div class="field">
                <label for="wb-dt-feeder-key">
                  Feeder 鉴权密钥
                  <span v-if="wbDeviceTokenModal.feederHasKey" class="muted">
                    （已加密保存，留空不变）
                  </span>
                </label>
                <input
                  id="wb-dt-feeder-key"
                  v-model="wbDeviceTokenModal.feederApiKey"
                  type="password"
                  autocomplete="new-password"
                  :disabled="wbDeviceTokenModal.clearFeederApiKey"
                  placeholder="可选 Bearer / X-Feeder-Key"
                />
              </div>
              <div class="field">
                <label for="wb-dt-feeder-profile">默认 Profile（可选）</label>
                <input
                  id="wb-dt-feeder-profile"
                  v-model="wbDeviceTokenModal.feederDefaultProfile"
                  type="text"
                  autocomplete="off"
                  placeholder="留空请求 /token"
                />
              </div>
              <div class="field">
                <label for="wb-dt-feeder-interval">Feeder 轮询间隔（秒，15~600）</label>
                <input
                  id="wb-dt-feeder-interval"
                  v-model="wbDeviceTokenModal.feederIntervalSecs"
                  type="number"
                  min="15"
                  max="600"
                />
              </div>
              <div class="field" style="justify-content: flex-end">
                <div class="row" style="gap: 6px; align-items: center">
                  <input
                    id="wb-dt-feeder-private"
                    v-model="wbDeviceTokenModal.allowPrivateFeeder"
                    type="checkbox"
                  />
                  <label for="wb-dt-feeder-private" class="small" style="cursor: pointer">
                    允许访问回环 / 内网地址
                  </label>
                </div>
                <div
                  v-if="wbDeviceTokenModal.feederHasKey"
                  class="row"
                  style="gap: 6px; align-items: center; margin-top: 6px"
                >
                  <input
                    id="wb-dt-clear-feeder-key"
                    v-model="wbDeviceTokenModal.clearFeederApiKey"
                    type="checkbox"
                  />
                  <label for="wb-dt-clear-feeder-key" class="small" style="cursor: pointer">
                    清除已有 Feeder 密钥
                  </label>
                </div>
              </div>
            </div>

            <div class="quota-box">
              <span class="quota-title">手动推送全局令牌（仅驻内存，不落盘）</span>
              <div class="row" style="gap: 8px; flex-wrap: wrap; align-items: center">
                <label for="wb-dt-push-token" class="small muted">令牌</label>
                <input
                  id="wb-dt-push-token"
                  v-model="wbDeviceTokenModal.pushToken"
                  type="password"
                  autocomplete="off"
                  style="flex: 1; min-width: 200px"
                  placeholder="v3:..."
                />
                <label for="wb-dt-push-ttl" class="small muted">TTL(秒)</label>
                <input
                  id="wb-dt-push-ttl"
                  v-model="wbDeviceTokenModal.pushTtlSeconds"
                  type="number"
                  min="0"
                  max="86400"
                  style="width: 90px"
                />
                <button
                  type="button"
                  class="ghost sm"
                  :disabled="wbDeviceTokenModal.pushing"
                  @click="pushGlobalWorkBuddyDeviceToken"
                >
                  <span>推送</span>
                </button>
                <button
                  type="button"
                  class="ghost danger sm"
                  :disabled="wbDeviceTokenModal.pushing"
                  @click="clearAllWorkBuddyDeviceTokenPushes"
                >
                  <span>清除全部推送</span>
                </button>
              </div>
            </div>
          </div>
        </details>
      </div>

      <template #footer>
        <p v-if="wbDeviceTokenModal?.error" class="error">{{ wbDeviceTokenModal.error }}</p>
        <div class="row space-between">
          <button type="button" class="ghost" @click="closeWorkBuddyDeviceTokenModal">取消</button>
          <button
            type="button"
            class="primary"
            :disabled="Boolean(wbDeviceTokenModal?.saving)"
            @click="saveWorkBuddyDeviceTokenConfig"
          >
            {{ wbDeviceTokenModal?.saving ? '保存中…' : '保存风控配置' }}
          </button>
        </div>
      </template>
    </BaseModal>
  </section>
</template>

<style scoped>
/* 嵌入的 magpie 管理页面：撑满全屏弹窗正文区域，并保留最小高度避免塌缩为 0。 */
.magpie-web-frame {
  display: block;
  flex: 1;
  width: 100%;
  height: 100%;
  min-height: 320px;
  border: 0;
  background: var(--bg-elevated);
}

/* 顶部紧凑概览条 */
.overview-strip {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 16px;
  padding: 12px 18px;
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-lg);
  background: var(--bg-surface);
  box-shadow: var(--shadow-xs);
}

.strip-item {
  display: inline-flex;
  align-items: center;
  gap: 6px;
}

.strip-dot {
  width: 7px;
  height: 7px;
  border-radius: 999px;
  background: var(--text-muted);
  flex-shrink: 0;
}

.strip-dot.accent {
  background: var(--accent);
}

.strip-dot.ok {
  background: var(--ok);
}

.strip-dot.danger {
  background: var(--danger);
}

.strip-sep {
  width: 1px;
  height: 14px;
  background: var(--border-subtle);
}

/* 接入点卡片内部双栏布局 */
.instance-card {
  gap: 14px;
  transition:
    border-color 0.16s ease,
    box-shadow 0.16s ease;
}

.instance-card:hover {
  border-color: var(--border-strong);
}

.instance-card.is-degraded {
  border-color: var(--danger-border);
}

.instance-card-head {
  align-items: center;
  gap: 10px 14px;
  flex-wrap: wrap;
}

.instance-title-row {
  gap: 8px;
  flex-wrap: wrap;
}

.instance-health-dot {
  width: 8px;
  height: 8px;
  border-radius: 999px;
  flex-shrink: 0;
  background: var(--text-muted);
}

.instance-health-dot.ok {
  background: var(--ok);
}

.instance-health-dot.warn {
  background: var(--warn);
}

.instance-health-dot.danger {
  background: var(--danger);
}

.instance-health-dot.muted {
  background: var(--text-muted);
}

.instance-card-actions {
  gap: 6px;
  flex-wrap: wrap;
}

.instance-meta-bar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 6px 14px;
}

.instance-meta-items {
  gap: 6px 14px;
  flex-wrap: wrap;
}

.instance-meta-refs {
  gap: 6px;
  flex-wrap: wrap;
}

.instance-body-grid {
  display: grid;
  grid-template-columns: minmax(0, 1.2fr) minmax(0, 1fr);
  gap: 16px;
  align-items: start;
}

.instance-body-col {
  display: flex;
  flex-direction: column;
  gap: 6px;
  min-width: 0;
}

.instance-col-label {
  font-size: 12px;
  color: var(--text-muted);
}

.key-pill {
  font-size: 12px;
  padding: 2px 8px;
  border-radius: var(--radius-sm);
  background: var(--bg-subtle);
  color: var(--text-secondary);
}

.instance-summary-line {
  display: flex;
  align-items: center;
  gap: 6px;
  padding-top: 8px;
  border-top: 1px solid var(--border-subtle);
  font-size: 12.5px;
  color: var(--text-secondary);
}

/* 新建 / 编辑弹窗统一分组卡片 */
.edit-form-stack {
  gap: 12px;
}

.edit-card {
  padding: 14px 16px;
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-md);
  background: var(--bg-surface);
}

.edit-card-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  flex-wrap: wrap;
  padding-bottom: 8px;
  border-bottom: 1px solid var(--border-subtle);
}

.preset-summary-bar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 8px;
  padding: 10px 12px;
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-md);
  background: var(--bg-elevated);
}

/* 弹窗内 4x2 预设选择卡片网格 */
.preset-grid {
  display: grid;
  grid-template-columns: repeat(4, minmax(0, 1fr));
  gap: 8px;
}

.preset-card {
  display: flex;
  flex-direction: column;
  align-items: flex-start;
  gap: 6px;
  padding: 10px 12px;
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-md);
  background: var(--bg-surface);
  color: var(--text-primary);
  cursor: pointer;
  text-align: left;
  transition:
    border-color 0.14s ease,
    background 0.14s ease;
}

.preset-card:hover:not(:disabled) {
  border-color: var(--border-strong);
  background: var(--bg-elevated);
}

.preset-card.active {
  border-color: var(--accent);
  background: var(--accent-soft);
}

.preset-card:disabled {
  cursor: not-allowed;
  opacity: 0.72;
}

.preset-card-top {
  width: 100%;
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 4px;
}

.preset-card-name {
  font-size: 13px;
  font-weight: 600;
  color: var(--text-primary);
}

.preset-card.active .preset-card-name {
  color: var(--accent);
}

.preset-card-check {
  display: inline-flex;
  color: var(--accent);
  flex-shrink: 0;
}

.preset-card-badge {
  font-size: 11px;
  padding: 1px 6px;
}

.preset-endpoint-bar {
  display: flex;
  flex-wrap: wrap;
  gap: 10px 18px;
  padding: 9px 12px;
  border-radius: var(--radius-md);
  border: 1px solid var(--border-subtle);
  background: var(--bg-elevated);
}

/* 账号池认证提示卡片 */
.auth-info-card {
  display: flex;
  align-items: flex-start;
  gap: 10px;
  padding: 12px 14px;
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-md);
  background: var(--bg-elevated);
  color: var(--accent);
}

/* 统一自动化开关组 */
.toggle-group {
  display: flex;
  flex-direction: column;
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-md);
  background: var(--bg-surface);
  overflow: hidden;
}

.toggle-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 16px;
  padding: 12px 14px;
}

.toggle-row + .toggle-row {
  border-top: 1px solid var(--border-subtle);
}

.toggle-text {
  display: flex;
  flex-direction: column;
  gap: 2px;
  min-width: 0;
}

.toggle-label {
  font-size: 13.5px;
  font-weight: 600;
  color: var(--text-primary);
  cursor: pointer;
}

.switch {
  position: relative;
  display: inline-flex;
  align-items: center;
  flex-shrink: 0;
  cursor: pointer;
}

.switch input {
  position: absolute;
  opacity: 0;
  width: 0;
  height: 0;
}

.switch-track {
  width: 40px;
  height: 22px;
  border-radius: 999px;
  background: var(--bg-hover);
  border: 1px solid var(--border-strong);
  position: relative;
  transition:
    background 0.16s ease,
    border-color 0.16s ease;
}

.switch-track::after {
  content: '';
  position: absolute;
  top: 2px;
  left: 2px;
  width: 16px;
  height: 16px;
  border-radius: 999px;
  background: #ffffff;
  box-shadow: var(--shadow-xs);
  transition: transform 0.16s ease;
}

.switch input:checked + .switch-track {
  background: var(--accent);
  border-color: var(--accent);
}

.switch input:checked + .switch-track::after {
  transform: translateX(18px);
}

.switch input:focus-visible + .switch-track {
  outline: 2px solid var(--accent);
  outline-offset: 2px;
}

@media (max-width: 760px) {
  .instance-body-grid {
    grid-template-columns: 1fr;
  }

  .preset-grid {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }

  .strip-sep {
    display: none;
  }
}
</style>
