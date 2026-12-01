/**
 * Admin 重新授权 (reauthorize) + 手机管理 (phone management) API endpoints.
 * Backed by the isolated internal/reauthorize backend package.
 */

import { apiClient } from '../client'

export interface PickupMethod {
  id: string
  group: 'microsoft' | 'icloud' | 'ac' | 'temp' | '2fa'
  name: string
  requires: string[]
  desc: string
}

export interface ReauthorizeConfig {
  oauth_issuer?: string
  oauth_client_id?: string
  oauth_redirect_uri?: string
  otp_timeout_sec?: number
  phone_pool_max_usage?: number
  phone_cooldown_sec?: number
  add_phone_max_attempts?: number
  fail_on_phone_verification?: boolean
  phone_pool_text?: string
  sms_activate_api_url?: string
  sms_activate_api_key?: string
  sms_activate_country_id?: number
  sms_activate_operator_id?: number
  sms_api_base_url?: string
  sms_api_token?: string
  sms_api_app_id?: number
  sms_api_type?: number
  sms_api_expiry?: number
  sms_api_buy_count?: number
  sms_api_min_buy_interval_sec?: number
  default_proxy?: string
  request_timeout_sec?: number
  auto_reauth_concurrency?: number
  /**
   * 遇到密码页时如何处理：email_otp=直接邮箱验证码（不提交密码），
   * password=使用取件信息中的密码登录。
   */
  oauth_password_login_mode?: string
}

export interface PhoneEntry {
  phone: string
  sms_url?: string
  from_api?: boolean
  order_id?: string
  used: number
}

export interface BannedPhone {
  reason: string
  banned_at: string
  unban_at?: string
}

export interface PhonePoolState {
  entries: PhoneEntry[]
  used: Record<string, number>
  banned: Record<string, BannedPhone>
  last_used: Record<string, string>
  purchased_at: Record<string, string>
  sources_text: string
}

export interface PhonePoolView {
  config: ReauthorizeConfig
  phone_pool: PhonePoolState
}

export interface AuthLogEntry {
  time: string
  level: 'info' | 'warn' | 'error' | 'success' | 'debug'
  message: string
}

export interface AuthJobState {
  account_id: number
  method: string
  started_at: string
  finished_at?: string
  status: 'none' | 'running' | 'success' | 'failed'
  error?: string
  log: AuthLogEntry[]
}

// ---------------------------------------------------------------------------
// 取件配置 (Pickup chain / rotation config)
// ---------------------------------------------------------------------------

export interface PickupChainStep {
  method: string
  name?: string
  duration_sec: number
  enabled: boolean
}

export interface PickupConfigView {
  steps: PickupChainStep[]
  repeat_rounds: number
  total_duration_sec: number
}

// ---------------------------------------------------------------------------
// 自动匹配结果 (reauthorize-match)
// ---------------------------------------------------------------------------

export interface ReauthorizeMatchResult {
  matched: boolean
  method_id?: string
  group?: string
  pickup_info?: string
  error?: string
}

/** List available 取件方式 (微软账号 / iCloud账号). */
export async function listMethods(): Promise<PickupMethod[]> {
  const { data } = await apiClient.get<PickupMethod[]>('/admin/reauthorize/methods')
  return data
}

/** Global reauthorize config. */
export async function getConfig(): Promise<ReauthorizeConfig> {
  const { data } = await apiClient.get<ReauthorizeConfig>('/admin/reauthorize/config')
  return data
}

export async function updateConfig(partial: ReauthorizeConfig): Promise<ReauthorizeConfig> {
  const { data } = await apiClient.put<ReauthorizeConfig>('/admin/reauthorize/config', partial)
  return data
}

/** 手机管理 aggregate state (config + pool). */
export async function getPhones(): Promise<PhonePoolView> {
  const { data } = await apiClient.get<PhonePoolView>('/admin/reauthorize/phones')
  return data
}

/** Import a "phone----sms_url" pool literal. */
export async function importPhones(text: string): Promise<{ imported: number; total: PhonePoolState }> {
  const { data } = await apiClient.post('/admin/reauthorize/phones/import', { text })
  return data
}

/**
 * Phone pool action: ban | unban | reset | clear-banned | clear-used | clear-all.
 * The phones list is only required for ban/unban/reset.
 */
export async function phoneAction(
  action: 'ban' | 'unban' | 'reset' | 'clear-banned' | 'clear-used' | 'clear-all',
  phones: string[] = [],
  reason = ''
): Promise<Record<string, number>> {
  const { data } = await apiClient.post(`/admin/reauthorize/phones/action?action=${action}`, { phones, reason })
  return data
}

/** Persisted 授权日志 for an account. */
export async function getAuthLog(accountId: number): Promise<AuthJobState> {
  const { data } = await apiClient.get<AuthJobState>(`/admin/accounts/${accountId}/reauthorize-log`)
  return data
}

/** Preview auto-match result for an account (no job started). */
export async function getReauthorizeMatch(accountId: number): Promise<ReauthorizeMatchResult> {
  const { data } = await apiClient.get<ReauthorizeMatchResult>(`/admin/accounts/${accountId}/reauthorize-match`)
  return data
}

/** Get the 取件轮询链 config (Nerver→寻游→Graph, durations, repeat rounds). */
export async function getPickupConfig(): Promise<PickupConfigView> {
  const { data } = await apiClient.get<PickupConfigView>('/admin/reauthorize/pickup-config')
  return data
}

/** Update the 取件轮询链 config. */
export async function updatePickupConfig(partial: {
  steps?: PickupChainStep[]
  repeat_rounds?: number
}): Promise<PickupConfigView> {
  const { data } = await apiClient.put<PickupConfigView>('/admin/reauthorize/pickup-config', partial)
  return data
}

export default {
  listMethods,
  getConfig,
  updateConfig,
  getPhones,
  importPhones,
  phoneAction,
  getAuthLog,
  getReauthorizeMatch,
  getPickupConfig,
  updatePickupConfig,
}
