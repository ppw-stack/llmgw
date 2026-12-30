/**
 * 管理台接口的数据结构，与 Go 端（internal/server）的 JSON 字段一一对应。
 *
 * 约定：后端 omitempty 的字段用可选属性表示；其余字段一律显式声明，
 * 避免用 any 绕过类型检查。
 */

/** GET /admin/api/me */
export interface Me {
  username: string;
  api_token: string;
}

/** 上游接入点的一个协议入口 */
export interface InstanceEndpoint {
  protocol: 'openai' | 'anthropic';
  base_url: string;
}

/** 接入点实时熔断器状态 */
export interface BreakerStatus {
  open: boolean;
  failures: number;
  cooldown_secs?: number;
}

/** GET /admin/api/instances 中的单个上游接入点 */
/** WorkBuddy 登录账号摘要 */
export interface WorkBuddyAccountView {
  uid: string;
  nickname?: string;
  type?: string;
  enterprise_id?: string;
  expires_at?: string;
  refresh_expires_at?: string;
  device_id?: string;
  device_token_profile?: string;
  device_token_ready?: boolean;
  device_token_stale?: boolean;
  device_token_source?: string;
  proxy_url?: string;
  proxy_has_auth?: boolean;
  session_dead?: boolean;
  session_dead_at?: string;
  session_dead_reason?: string;
  last_checkin_date?: string;
  last_checkin_at?: string;
  last_checkin_status?: string;
  checkin_status?: WorkBuddyCheckinStatus;
  travel_status?: WorkBuddyTravelStatus;
  credits?: WorkBuddyCreditsInfo;
  expired?: boolean;
}

/** 等待完成的 WorkBuddy 浏览器登录 */
export interface WorkBuddyLoginView {
  login_id: string;
  auth_url?: string;
  status: 'pending' | 'error';
  error?: string;
  expires_at?: string;
  proxy_url?: string;
  proxy_has_auth?: boolean;
}

/** WorkBuddy X-Device-Token 脱敏配置 */
export interface WorkBuddyDeviceTokenConfigView {
  sdk_enabled: boolean;
  sdk_interval_secs: number;
  client_platform?: string;
  effective_platform: string;
  feeder_url?: string;
  feeder_has_key: boolean;
  feeder_default_profile?: string;
  feeder_interval_secs: number;
  allow_private_feeder: boolean;
  has_push_token: boolean;
}

/** 后台令牌供给器（内置 SDK 或 HTTP Feeder）运行状态 */
export interface WorkBuddyDeviceTokenRunnerStatus {
  enabled: boolean;
  running?: boolean;
  last_attempt_at?: string;
  last_success_at?: string;
  next_attempt_at?: string;
  last_error?: string;
}

/** 已下载托管的官方 Turing SDK 元信息 */
export interface WorkBuddyManagedSDKInfo {
  installed: boolean;
  platform?: string;
  workbuddy_version?: string;
  node_version?: string;
  variant?: string;
  installed_at?: string;
  uses_wine?: boolean;
  pump_compiled?: boolean;
}

/** 官方 SDK 下载与初始化状态 */
export interface WorkBuddyBootstrapStatusView {
  state:
    | 'idle'
    | 'downloading_sdk'
    | 'extracting_sdk'
    | 'downloading_node'
    | 'initializing'
    | 'ready'
    | 'error';
  message?: string;
  error?: string;
  updated_at?: string;
  supported: boolean;
  host_os: string;
  host_arch: string;
  missing_deps?: string[];
  managed_sdk?: WorkBuddyManagedSDKInfo;
}

/** 单账号 X-Device-Token 脱敏状态 */
export interface WorkBuddyAccountDeviceTokenStatus {
  uid: string;
  profile?: string;
  ready: boolean;
  stale?: boolean;
  source: string;
  isolated?: boolean;
  token_prefix?: string;
  token_len?: number;
  updated_at?: string;
  expires_at?: string;
}

/** 实例级 X-Device-Token 脱敏状态 */
export interface WorkBuddyDeviceTokenStatusView {
  mode: string;
  source: string;
  ready: boolean;
  stale?: boolean;
  token_prefix?: string;
  token_len?: number;
  updated_at?: string;
  expires_at?: string;
  pushed_accounts: number;
  config: WorkBuddyDeviceTokenConfigView;
  sdk?: WorkBuddyDeviceTokenRunnerStatus;
  feeder?: WorkBuddyDeviceTokenRunnerStatus;
  bootstrap: WorkBuddyBootstrapStatusView;
  accounts?: WorkBuddyAccountDeviceTokenStatus[];
}

/** PUT /workbuddy/device-token/config 响应（仅在生成新推票密钥时返回一次明文） */
export interface WorkBuddyDeviceTokenConfigResponse extends WorkBuddyDeviceTokenStatusView {
  generated_push_token?: string;
}

/** trae-cn 账号池中的单个账号（脱敏视图） */
export interface TraeAccountView {
  status: string;
  uid?: string;
  name?: string;
  email?: string;
  device_id?: string;
  expires_at?: number;
  refresh_expires_at?: number;
  has_token: boolean;
  last_error?: string;
  auth_time?: number;
  last_checkin_date?: string;
  last_checkin_outcome?: string;
  last_checkin_credit?: number;
}

/** trae-cn 预设接入点的多账号池登录状态 */
export interface TraeAuthView {
  status: string;
  accounts: TraeAccountView[];
  auth_url?: string;
  login_expire_at?: number;
  last_error?: string;
}

/** workbuddy 预设接入点的登录状态 */
export interface WorkBuddyAuthView {
  status: 'idle' | 'pending' | 'authenticated' | 'expired' | 'error';
  accounts: WorkBuddyAccountView[];
  logins?: WorkBuddyLoginView[];
  device_token?: WorkBuddyDeviceTokenStatusView;
  error?: string;
}

/** WorkBuddy 账号积分（credits）快照 */
export interface WorkBuddyCreditsInfo {
  remaining: number;
  total: number;
  used: number;
  unlimited?: boolean;
  plan?: string;
  earliest_expiry?: string;
  expiring_packages?: WorkBuddyCreditPackage[];
  updated_at?: string;
}

export interface WorkBuddyCreditPackage {
  package_code?: string;
  package_name?: string;
  remaining: number;
  expires_at?: string;
  grant_source?: string;
  grant_reason?: string;
}

export interface WorkBuddyCheckinMilestone {
  days: number;
  type: string;
  credit: number;
  claimed: boolean;
}

export interface WorkBuddyCheckinTierInfo {
  current: { daily_credit: number; max_credits: number };
  upgrades?: { daily_credit: number; max_credits: number; max_credits_diff: number }[];
}

export interface WorkBuddyCheckinStatus {
  active: boolean;
  today_checked_in: boolean;
  streak_days: number;
  daily_credit: number;
  today_credit: number;
  is_streak_day: boolean;
  next_streak_day: number;
  streak_bonus_days?: unknown;
  streak_bonus_credit?: unknown;
  checkin_dates?: string[];
  total_credits: number;
  cumulative_days: number;
  milestones?: WorkBuddyCheckinMilestone[];
  tier_info?: WorkBuddyCheckinTierInfo;
  start_time?: unknown;
  end_time?: unknown;
  theme_name?: unknown;
  season?: unknown;
  activity_name?: unknown;
  claim_button_text?: unknown;
  action_button?: unknown;
  updated_at?: string;
}

/** 猫猫（Buddy）旅行状态 */
export interface WorkBuddyTravelStatus {
  state: string;
  daily_limit_reached: boolean;
  buddy_id?: number;
  record_id?: number;
  depart_at?: number;
  arrive_at?: number;
  server_now?: number;
  duration_hours?: number;
  reward_credit?: number;
  reward_type?: string;
  reward_energy?: number;
  updated_at?: string;
  location?: unknown;
  letter?: unknown;
  use_deeplink?: string;
}

/** POST /admin/api/instances/{id}/workbuddy/login 的响应 */
export interface WorkBuddyLoginResponse {
  login_id: string;
  auth_url: string;
  expires_in: number;
  proxy_url?: string;
  proxy_has_auth?: boolean;
}

/** Loomy 单账号双钱包积分快照 */
export interface LoomyPointsSnapshot {
  has_daily: boolean;
  daily_remaining: number;
  daily_limit?: number;
  has_daily_limit?: boolean;
  daily_spent?: number;
  has_permanent: boolean;
  permanent: number;
  resets_at?: string;
  fetched_at: string;
}

/** Loomy 账号池中的单个账号（脱敏视图） */
export interface LoomyAccountView {
  uid: string;
  phone_mask: string;
  signed_in_at?: string;
  expires_at?: string;
  has_web_session: boolean;
  proxy_url?: string;
  proxy_has_auth?: boolean;
  session_dead?: boolean;
  dead_reason?: string;
  points?: LoomyPointsSnapshot;
  last_checkin_date?: string;
  last_checkin_outcome?: string;
  last_checkin_message?: string;
}

/** loomy 预设接入点的多账号池状态 */
export interface LoomyAuthView {
  logged_in: boolean;
  accounts: LoomyAccountView[];
}

/** AtomCode 限流窗口快照 */
export interface AtomCodeQuotaWindow {
  name: string;
  unit: string;
  span_seconds: number;
  used_pct: number;
  amount?: number;
  limit?: number;
  resets_at?: string;
  reset_secs?: number;
}

/** AtomCode 单账号套餐额度快照 */
export interface AtomCodeQuotaSnapshot {
  plan?: string;
  expires_at?: string;
  windows?: AtomCodeQuotaWindow[];
  updated_at?: number;
}

/** AtomCode 账号池中的单个账号（脱敏视图） */
export interface AtomCodeAccountView {
  uid: string;
  email?: string;
  name?: string;
  account_id?: string;
  source?: string;
  status: string;
  expires_at?: number;
  proxy_url?: string;
  last_error?: string;
  last_checkin_date?: string;
  last_checkin_status?: string;
  last_checkin_message?: string;
  quota?: AtomCodeQuotaSnapshot;
}

/** atomcode 预设接入点的多账号池状态 */
export interface AtomCodeAuthView {
  status: string;
  login_url?: string;
  login_state?: string;
  error?: string;
  accounts: AtomCodeAccountView[];
}

/** AutoClaw CN 单账号积分钱包快照 */
export interface AutoClawWallets {
  total_balance: number;
  wallets?: { name?: string; scope?: string; balance: number }[];
  expiring_at?: string;
  expiring_amount?: number;
  fetched_at?: string;
}

/** AutoClaw CN 账号池中的单个账号（脱敏视图） */
export interface AutoClawAccountView {
  uid: string;
  display_name?: string;
  phone_mask?: string;
  signed_in_at?: string;
  expires_at?: string;
  has_refresh_token: boolean;
  proxy_url?: string;
  proxy_has_auth?: boolean;
  session_dead?: boolean;
  dead_reason?: string;
  wallets?: AutoClawWallets;
  last_checkin_date?: string;
  last_checkin_outcome?: string;
  last_checkin_message?: string;
}

/** autoclaw-cn 预设接入点的多账号池状态 */
export interface AutoClawAuthView {
  logged_in: boolean;
  accounts: AutoClawAccountView[];
}

export interface Instance {
  id: number;
  name: string;
  preset?: string;
  preset_name?: string;
  source: 'builtin' | 'custom';
  docs_url?: string;
  key_hint: string;
  /** 额度查询凭证：火山方舟等厂商用它读取套餐额度 */
  quota_credential?: QuotaCredentialView;
  endpoints: InstanceEndpoint[];
  /** 该接入点支持的上游模型名，模型引用它的前提 */
  models: string[];
  /** 是否放行指向 loopback / 内网 / 云元数据地址的上游 */
  allow_private_upstream: boolean;
  /** 上游要求会话粘性时使用的请求头名（内置端点会自带） */
  session_header?: string;
  /** 除 429 / 5xx 之外，额外触发候选切换的状态码 */
  failover_statuses: number[];
  /** 可选网络代理地址（含密码时仅回显脱敏后的值） */
  proxy_url?: string;
  /** 已配置的代理是否包含认证密码 */
  proxy_has_auth?: boolean;
  /** magpie 网关管理页面的配置；仅 magpie 预设接入点且已配置时存在 */
  magpie_web?: MagpieWebView;
  /** workbuddy 预设接入点的登录状态 */
  workbuddy_auth?: WorkBuddyAuthView;
  /** workbuddy 预设接入点是否开启每日自动签到 */
  workbuddy_auto_checkin: boolean;
  /** workbuddy 预设接入点是否开启自动派猫猫旅行 */
  workbuddy_auto_travel: boolean;
  /** minimax-code 预设接入点的 OAuth 登录状态 */
  minimax_code_auth?: MiniMaxCodeAuthView;
  /** minimax-code 预设接入点是否开启每日自动签到 */
  minimax_code_auto_checkin: boolean;
  /** minimax-code 最近一次成功签到的日期（Asia/Shanghai） */
  minimax_code_last_checkin_date?: string;
  /** trae-cn 预设接入点的登录状态 */
  trae_auth?: TraeAuthView;
  /** trae-cn 预设接入点是否开启每日自动签到 */
  trae_auto_checkin: boolean;
  /** trae-cn 最近一次签到或结算的日期（Asia/Shanghai） */
  trae_last_checkin_date?: string;
  /** loomy 预设接入点的多账号池状态 */
  loomy_auth?: LoomyAuthView;
  /** loomy 预设接入点是否开启每日自动签到 */
  loomy_auto_checkin: boolean;
  /** atomcode 预设接入点的多账号池状态 */
  atomcode_auth?: AtomCodeAuthView;
  /** atomcode 预设接入点是否开启每日自动领取/签到 */
  atomcode_auto_checkin: boolean;
  /** atomcode 最近一次签到或结算的日期（Asia/Shanghai） */
  atomcode_last_checkin_date?: string;
  /** autoclaw-cn 预设接入点的多账号池状态 */
  autoclaw_auth?: AutoClawAuthView;
  /** autoclaw-cn 预设接入点是否开启每日自动签到 */
  autoclaw_auto_checkin: boolean;
  /** 实时熔断状态 */
  breaker?: BreakerStatus;
  max_fails: number;
  cooldown_secs: number;
  timeout_secs: number;
  created_at: string;
  updated_at: string;
}

/** 新建 / 更新上游接入点时提交的内容 */
export interface InstancePayload {
  name: string;
  /** 仅内置端点模式提交，且创建后不可更改 */
  preset?: string;
  /** 新建必填；编辑时留空表示保留原有 Key */
  api_key?: string;
  /** 额度查询凭证：新建时可选；编辑时整组提交才替换，留空表示保留原有凭证 */
  quota_credential?: {
    access_key_id: string;
    secret_access_key: string;
  };
  /** 仅自定义端点模式提交 */
  endpoints?: InstanceEndpoint[];
  /** 必填：该接入点支持的上游模型名 */
  models: string[];
  /**
   * 是否放行指向 loopback / 内网 / 云元数据地址的上游。
   *
   * 后端按「省略即关闭」处理，所以每次保存都要显式带上当前值；
   * 不带就会把已放行的内网上游悄悄关掉。
   */
  allow_private_upstream?: boolean;
  /** 会话头名；空字符串表示按内置端点的默认值处理 */
  session_header?: string;
  /**
   * 额外触发候选切换的状态码（400-599）。
   * 后端按「追加」处理：429 与 5xx 始终可切换，这里只补厂商特有的。
   */
  failover_statuses?: number[];
  /** 可选网络代理地址；编辑时省略表示保留原有配置，空字符串表示清除 */
  proxy_url?: string;
  /**
   * magpie 网关管理页面的配置；编辑时省略表示保留原有配置，
   * url 与 key 都为空表示清除
   */
  magpie_web?: MagpieWebPayload;
  /** workbuddy 预设接入点是否开启每日自动签到 */
  workbuddy_auto_checkin?: boolean;
  /** workbuddy 预设接入点是否开启自动派猫猫旅行 */
  workbuddy_auto_travel?: boolean;
  /** minimax-code 预设接入点是否开启每日自动签到 */
  minimax_code_auto_checkin?: boolean;
  /** trae-cn 预设接入点是否开启每日自动签到 */
  trae_auto_checkin?: boolean;
  /** loomy 预设接入点是否开启每日自动签到 */
  loomy_auto_checkin?: boolean;
  /** atomcode 预设接入点是否开启每日自动领取/签到 */
  atomcode_auto_checkin?: boolean;
  /** autoclaw-cn 预设接入点是否开启每日自动签到 */
  autoclaw_auto_checkin?: boolean;
  max_fails?: number;
  cooldown_secs?: number;
  timeout_secs?: number;
}

/** MiniMax Code 进行中的设备授权登录尝试 */
export interface MiniMaxCodeLoginView {
  id: string;
  status: 'pending' | 'error';
  verification_url?: string;
  user_code?: string;
  proxy_url?: string;
  expires_at?: string;
  error?: string;
}

/** MiniMax Code 账号池中的单个账号 */
export interface MiniMaxCodeAccountView {
  id: string;
  user_id?: string;
  name?: string;
  email?: string;
  plan_tier?: string;
  has_token_plan?: boolean;
  expires_at?: string;
  logged_in_at?: string;
  last_checkin_date?: string;
  session_dead?: boolean;
  error?: string;
  proxy_url?: string;
  credits?: {
    Balance: string;
    UsedPct: number;
    Used: number;
    Total: number;
    RunsOutAt?: string;
    Free?: boolean;
  };
  credits_updated_at?: string;
}

/** MiniMax Code 预设接入点的 OAuth 多账号池状态 */
export interface MiniMaxCodeAuthView {
  status: 'logged_out' | 'pending' | 'logged_in' | 'expired';
  accounts: MiniMaxCodeAccountView[];
  logins?: MiniMaxCodeLoginView[];
  error?: string;
  has_legacy_key?: boolean;
}

/** magpie 管理页面的读形式：地址可见，Key 只回显脱敏提示 */
export interface MagpieWebView {
  url: string;
  key_hint?: string;
}

/** magpie 管理页面的写形式 */
export interface MagpieWebPayload {
  url: string;
  key: string;
}

/** 单个协议端点的连通性探测状态 */
export type EndpointTestStatus = 'ok' | 'reachable' | 'auth_error' | 'error';

/** 单个协议端点的连通性探测结果 */
export interface EndpointTestResult {
  protocol: 'openai' | 'anthropic';
  base_url: string;
  status: EndpointTestStatus;
  ok: boolean;
  http_status?: number;
  latency_ms: number;
  model_count?: number;
  message: string;
}

/** POST /admin/api/instances/{id}/test 与 /admin/api/instances/test 的响应 */
export interface InstanceTestResponse {
  ok: boolean;
  endpoints: EndpointTestResult[];
}

/** POST /admin/api/instances/test 测试未保存草稿时提交的内容 */
export interface InstanceTestPayload {
  instance_id?: number;
  preset?: string;
  api_key?: string;
  endpoints?: InstanceEndpoint[];
  allow_private_upstream: boolean;
  proxy_url?: string;
}

/** POST /admin/api/preset-models 返回的一个上游模型候选 */
export interface PresetModelCandidate {
  id: string;
  /** 上游声明的可用协议；为空表示上游没有提供该信息 */
  protocols?: ('openai' | 'anthropic')[];
}

/** POST /admin/api/preset-models 的响应 */
export interface PresetModelCandidates {
  models: PresetModelCandidate[];
  /** 预设自带的建议模型，查询失败时作为兜底 */
  suggested: string[];
  /** 上游列表的适用范围说明，或查询失败提示 */
  warning?: string;
}

/** GET /admin/api/provider-presets 中的内置端点预设 */
export interface InstancePreset {
  id: string;
  family: string;
  family_name: string;
  variant_name: string;
  default_name: string;
  docs_url: string;
  openai_base_url: string;
  anthropic_base_url: string;
  models: string[];
  /** 各上游模型的官方计费倍率（WorkBuddy credits），键为模型 ID，值为十进制字符串 */
  model_multipliers?: Record<string, string>;
  /** 地址由部署位置决定，控制台允许填写/覆盖端点 */
  self_hosted?: boolean;
  /** 通常位于本机或内网，控制台默认勾选「允许指向内网 / 本机地址」 */
  private_upstream?: boolean;
  /** 模型由上游决定，不内置，需从上游拉取 */
  dynamic_models?: boolean;
  /** 该预设的额度查询声明；没有则表示厂商不提供额度接口 */
  quota?: PresetQuota;
}

/** 内置端点的额度查询声明 */
export interface PresetQuota {
  /** 额度接口的类型：minimax-code */
  kind: string;
  /** 额度接口地址 */
  url?: string;
}

/** 额度查询凭证的只读视图：密钥只回显掩码 */
export interface QuotaCredentialView {
  access_key_id?: string;
  secret_hint?: string;
}

/** 套餐额度的一个窗口：5 小时、每周或每月 */
export interface QuotaWindow {
  /** 窗口标识：5h / weekly / monthly */
  id: string;
  /** 窗口的显示名 */
  label: string;
  /** 已用百分比，0 到 100 */
  used_pct: number;
  /** 窗口重置时间，RFC 3339；上游不返回时为空 */
  resets_at?: string;
  /** 窗口状态：ok / exhausted */
  status?: string;
}

/** 积分余额：部分厂商（MiniMax Code）在套餐窗口之外单独公布积分 */
export interface QuotaCredits {
  /** 剩余积分，厂商原始格式 */
  balance: string;
  /** 已用积分占授予总量的百分比，0 到 100 */
  used_pct: number;
  /** 已用积分 */
  used: number;
  /** 授予积分总量 */
  total: number;
  /** 最近一批积分的到期时间，RFC 3339 */
  runs_out_at?: string;
  /** 是否仍有未过期的签到积分 */
  free?: boolean;
}

/** GET /admin/api/quota 中单个接入点的额度 */
export interface QuotaReport {
  instance_id: number;
  instance: string;
  preset?: string;
  /** 该接入点的内置端点是否提供额度接口 */
  supported: boolean;
  windows: QuotaWindow[];
  /** 积分余额；仅部分厂商提供 */
  credits?: QuotaCredits;
  /** 查询上游的时间，RFC 3339 */
  fetched_at?: string;
  /** 查询失败的原因 */
  error?: string;
}

/** GET /admin/api/quota 的响应 */
export interface QuotaReports {
  reports: QuotaReport[] | null;
}

/** 候选接入点的一个时间窗口 */
export interface TimeWindow {
  /** 起始时刻，24 小时制 HH:MM */
  start: string;
  /** 结束时刻，24 小时制 HH:MM；早于 start 表示跨天 */
  end: string;
  /** 窗口内生效的优先级；为空表示不覆盖优先级 */
  priority?: number | null;
  /** 仅在窗口内可用，窗口外该候选不参与路由 */
  only?: boolean;
}

/** 模型绑定的一个候选接入点 + 该接入点上的具体模型 */
export interface ModelInstance {
  instance: string;
  /** 该候选真正发给上游的模型名，必须是接入点 models 声明里的一项 */
  upstream: string;
  priority: number;
  /** 该候选的时间窗口 */
  windows?: TimeWindow[];
}

/** 模型支持的路由调度策略 */
export type RoutingStrategy = 'failover' | 'round_robin' | 'least_used' | 'sticky';

/** 当前时刻某个候选的路由状态 */
export interface EffectiveCandidate {
  instance: string;
  /** 该候选发给上游的模型名 */
  upstream: string;
  /** 当前生效的优先级 */
  priority: number;
  /** 配置里的基础优先级 */
  base_priority: number;
  /** 当前是否可以服务该模型 */
  active: boolean;
  /** 当前命中的时间窗口 */
  window?: string;
  /** 是否因套餐额度已满/告急被自动降级到备选 */
  quota_degraded?: boolean;
  /** 已知的最高套餐窗口已用百分比（0-100） */
  quota_used_pct?: number;
}

/** GET /admin/api/models 中的单个模型 */
/** 按协议覆盖的模型元数据。留空的字段表示继承通用值。 */
export interface ModelMetadataOverride {
  context_length?: number;
  max_output_tokens?: number;
  capabilities?: string[];
}

/** 模型对外声明的可选元数据，用于 /models 接口与控制台展示。 */
export interface ModelMetadata {
  display_name?: string;
  context_length?: number;
  max_output_tokens?: number;
  capabilities?: string[];
  /** 按协议覆盖，key 为 openai / anthropic。 */
  protocols?: Record<string, ModelMetadataOverride>;
}

export interface Model {
  id: number;
  name: string;
  strategy: RoutingStrategy;
  /** 自定义元数据；为空时回退到内置预设的官方参数。 */
  metadata?: ModelMetadata;
  instances: ModelInstance[];
  /** 时间窗口使用的时区 */
  timezone: string;
  /** 计算生效顺序时的服务端时间 */
  server_time: string;
  /** 当前生效的候选顺序 */
  effective_candidates?: EffectiveCandidate[];
  created_at: string;
  updated_at: string;
}

/** 新建 / 更新模型时提交的内容 */
export interface ModelPayload {
  name: string;
  strategy: string;
  metadata?: ModelMetadata;
  instances: ModelInstance[];
}

/** GET /admin/api/keys 中的网关 Key */
export interface GatewayKey {
  id: number;
  name: string;
  prefix: string;
  enabled: boolean;
  /** 完整 Key，仅在管理台列表回显；旧版本创建的 Key 没有该字段 */
  key?: string;
  /** 单 Key 每分钟限速；0 表示沿用全局 server.key_rpm */
  rpm_limit: number;
  /** 单 Key 最大并发；0 表示沿用全局 server.key_max_concurrent */
  max_concurrent: number;
  /** 可选过期时间（RFC 3339） */
  expires_at?: string;
  /** 可选允许访问的模型名白名单；空数组表示不限制 */
  allowed_models: string[];
  created_at: string;
  last_used_at?: string;
}

/** POST /admin/api/keys 的响应，明文 Key 只在创建时返回一次 */
export interface CreatedKey {
  id: number;
  name: string;
  key: string;
  prefix: string;
  enabled: boolean;
  rpm_limit: number;
  max_concurrent: number;
  expires_at?: string;
  allowed_models: string[];
  created_at: string;
}

/** GET /admin/api/usage 中按天聚合的用量 */
export interface UsageDay {
  day: string;
  requests: number;
  prompt_tokens: number;
  completion_tokens: number;
  cache_read_tokens: number;
  cache_write_tokens: number;
}

/** GET /admin/api/usage 中按模型聚合的用量 */
export interface UsageByModel {
  model: string;
  requests: number;
}

/** GET /admin/api/usage 中按网关 Key 聚合的用量 */
export interface UsageByKey {
  key_id: number;
  name: string;
  requests: number;
}

/**
 * GET /admin/api/usage 的整体结构。
 *
 * 后端在统计区间内没有流量时返回 null 切片（而非空数组），故三个数组均为可空。
 */
export interface UsageReport {
  daily: UsageDay[] | null;
  by_model: UsageByModel[] | null;
  by_key: UsageByKey[] | null;
}

/** GET /admin/api/logs 中的一条请求日志 */
export interface LogEntry {
  id: number;
  ts: string;
  request_id: string;
  api_key_id: number;
  /** 调用令牌名称；Key 已删除时为空 */
  key_name: string;
  ingress_protocol: string;
  model: string;
  provider: string;
  endpoint: string;
  upstream_model: string;
  status: number;
  latency_ms: number;
  ttft_ms: number;
  prompt_tokens: number;
  completion_tokens: number;
  cache_read_tokens: number;
  cache_write_tokens: number;
  usage_estimated: boolean;
  error_code: string;
}
