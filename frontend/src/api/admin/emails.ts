/** Admin email mailbox management API. */
import { apiClient } from '../client'

export type EmailMailboxType = '2fa' | 'microsoft' | 'icloud' | 'ac' | 'camodel' | 'kyon888'

export interface Kyon888Config {
  cdk_configured: boolean
  country: string
}

export interface Kyon888CDKQuota {
  cdk_configured: boolean
  ok: boolean
  remaining: number
  quota: number
  used: number
  checked_at: string
  error?: string
}

export interface UpdateKyon888ConfigRequest {
  cdk?: string
  country?: string
}

export interface Kyon888AuthorizeOptions {
  country?: string
}

export interface Change2FALogLine {
  time?: string
  level?: string
  message: string
}

export interface Change2FALogResponse {
  status?: string
  error?: string
  secret?: string
  running?: boolean
  logs?: Change2FALogLine[]
}

/** A persisted mailbox/import record. Sensitive fields are intentionally optional. */
export interface EmailRecord {
  id: number | string
  type: EmailMailboxType | string
  email?: string | null
  phone?: string | null
  chatgpt_account_id?: string | null
  password?: string | null
  client_id?: string | null
  token?: string | null
  pickup_address?: string | null
  totp_secret?: string | null
  code?: string | null
  result_token?: string | null
  raw?: unknown
  created_at?: string | null
  updated_at?: string | null
  status?: string | null
  error?: string | null
  auth_status?: string | null  // "pending" | "authorized" | "failed"
  auth_error?: string | null
  auth_at?: string | null
  auth_batch_id?: string | null
  auth_job_id?: string | null
  auth_raw?: unknown
  batch_id?: string | null
  batch_name?: string | null
  batch_created_at?: string | null
  totp_run_status?: string | null
  totp_error?: string | null
  totp_changed_at?: string | null
  totp_account_state?: string | null
  totp_plan?: string | null
  totp_log?: Change2FALogLine[] | null
  [key: string]: unknown
}

/** Metadata for one import operation. Records are linked by batch_id. */
export interface EmailBatch {
  batch_id: string
  batch_name?: string | null
  batch_created_at?: string | null
  type?: EmailMailboxType | string
  count?: number
  items?: EmailRecord[]
  [key: string]: unknown
}

export interface EmailListResponse {
  items: EmailRecord[]
  total: number
  batches?: EmailBatch[]
}

export interface EmailImportResponse {
  imported?: number
  items?: EmailRecord[]
  total?: number
  batch?: EmailBatch
  batch_id?: string
  [key: string]: unknown
}

/** Result returned when all AC authorization-code records are redeemed again. */
export interface EmailRefreshAllResponse {
  items?: EmailRecord[]
  refreshed?: number
  failed?: number
  failures?: Array<{ id: number | string; code?: string; error?: string }>
  [key: string]: unknown
}

function normalizeList(payload: unknown): EmailListResponse {
  // Keep the client tolerant of older backend responses (array or {data:{items}}).
  const value = payload as Record<string, unknown> | EmailRecord[] | null | undefined
  if (Array.isArray(value)) return { items: value as EmailRecord[], total: value.length, batches: [] }
  if (!value || typeof value !== 'object') return { items: [], total: 0, batches: [] }
  const rawRecord = value as Record<string, unknown>
  // Be tolerant when this helper is used against an un-intercepted Axios
  // response (`{ data: { items, batches } }`) in tests or embedded clients.
  const record = rawRecord.data && typeof rawRecord.data === 'object' && !Array.isArray(rawRecord.data)
    ? rawRecord.data as Record<string, unknown>
    : rawRecord
  const items = Array.isArray(record.items) ? record.items : []
  const total = typeof record.total === 'number' ? record.total : items.length
  const batches = Array.isArray(record.batches)
    ? record.batches.filter((batch): batch is EmailBatch => {
      return !!batch && typeof batch === 'object' && typeof (batch as Record<string, unknown>).batch_id === 'string'
    })
    : []
  return { items: items as EmailRecord[], total, batches }
}

export async function list(type?: EmailMailboxType): Promise<EmailListResponse> {
  const { data } = await apiClient.get<unknown>('/admin/emails', {
    params: type ? { type } : undefined
  })
  return normalizeList(data)
}

export async function get(id: number | string): Promise<EmailRecord> {
  const { data } = await apiClient.get<EmailRecord>(`/admin/emails/${encodeURIComponent(String(id))}`)
  return data || ({ id, type: 'ac' } as EmailRecord)
}

export async function importEmails(type: EmailMailboxType, content: string, batchName?: string): Promise<EmailImportResponse> {
  const payload: Record<string, string> = { type, content }
  if (batchName?.trim()) payload.batch_name = batchName.trim()
  const { data } = await apiClient.post<EmailImportResponse>('/admin/emails/import', payload)
  return data || {}
}

export async function remove(id: number | string): Promise<unknown> {
  const { data } = await apiClient.delete(`/admin/emails/${encodeURIComponent(String(id))}`)
  return data
}

export async function clear(type?: EmailMailboxType): Promise<unknown> {
  const { data } = await apiClient.delete('/admin/emails', {
    params: type ? { type } : undefined
  })
  return data
}

/** Delete only one import batch, leaving other imports in the tab intact. */
export async function clearBatch(batchId: string, type?: EmailMailboxType): Promise<unknown> {
  const { data } = await apiClient.delete(
    `/admin/emails/batches/${encodeURIComponent(batchId)}`,
    { params: type ? { type } : undefined }
  )
  return data
}

export async function refresh(id: number | string): Promise<EmailRecord> {
  const { data } = await apiClient.post<EmailRecord>(
    `/admin/emails/${encodeURIComponent(String(id))}/refresh`
  )
  return data || ({ id, type: 'ac' } as EmailRecord)
}

/** Re-redeem every persisted AC or CAMODEL authorization-code record. */
export async function refreshAll(type: Extract<EmailMailboxType, 'ac' | 'camodel'> = 'ac'): Promise<EmailRefreshAllResponse> {
  const path = type === 'camodel' ? '/admin/emails/camodel/refresh-all' : '/admin/emails/ac/refresh-all'
  const { data } = await apiClient.post<EmailRefreshAllResponse>(path)
  return data || {}
}

export async function getKyon888Config(): Promise<Kyon888Config> {
  const { data } = await apiClient.get<Kyon888Config>('/admin/emails/kyon888/config')
  return data || { cdk_configured: false, country: 'JP' }
}

export async function updateKyon888Config(request: UpdateKyon888ConfigRequest): Promise<Kyon888Config> {
  const { data } = await apiClient.put<Kyon888Config>('/admin/emails/kyon888/config', request)
  return data || { cdk_configured: false, country: request.country || 'JP' }
}

export async function checkKyon888CDK(): Promise<Kyon888CDKQuota> {
  const { data } = await apiClient.post<Kyon888CDKQuota>('/admin/emails/kyon888/cdk/check')
  return data || { cdk_configured: false, ok: false, remaining: 0, quota: 0, used: 0, checked_at: '' }
}

/**
 * Start a single email reauthorize SSE stream.
 * Returns the raw fetch Response for the caller to consume the SSE stream.
 */
export async function reauthorizeEmail(
  emailId: number | string,
  proxy?: string,
  signal?: AbortSignal,
  options?: Kyon888AuthorizeOptions
): Promise<Response> {
  const params = new URLSearchParams()
  if (proxy) params.set('proxy', proxy)
  const qs = params.toString() ? `?${params.toString()}` : ''
  return fetch(`/api/v1/admin/emails/${encodeURIComponent(String(emailId))}/reauthorize${qs}`, {
    method: 'POST',
    headers: {
      Authorization: `Bearer ${localStorage.getItem('auth_token')}`,
      'Content-Type': 'application/json'
    },
    body: JSON.stringify(options || {}),
    signal
  })
}

/**
 * Start a batch email reauthorize SSE stream.
 * Returns the raw fetch Response for the caller to consume the SSE stream.
 */
export async function batchReauthorizeEmails(
  emailIds: (number | string)[],
  concurrency: number,
  proxy: string,
  signal?: AbortSignal,
  options?: Kyon888AuthorizeOptions
): Promise<Response> {
  return fetch('/api/v1/admin/emails/batch-reauthorize', {
    method: 'POST',
    headers: {
      Authorization: `Bearer ${localStorage.getItem('auth_token')}`,
      'Content-Type': 'application/json'
    },
    body: JSON.stringify({ email_ids: emailIds.map(Number), concurrency, proxy, ...(options || {}) }),
    signal
  })
}

/**
 * Start a headless 2FA rotation SSE stream for one 2FA mailbox record.
 */
export async function change2FAEmail(
  emailId: number | string,
  proxy?: string | null,
  signal?: AbortSignal
): Promise<Response> {
  const body: Record<string, string> = {}
  if (proxy && proxy.trim()) {
    body.proxy = proxy.trim()
  }
  return fetch(`/api/v1/admin/emails/${encodeURIComponent(String(emailId))}/change-2fa`, {
    method: 'POST',
    headers: {
      Authorization: `Bearer ${localStorage.getItem('auth_token')}`,
      'Content-Type': 'application/json'
    },
    body: JSON.stringify(body),
    signal
  })
}

export async function cancelChange2FAEmail(emailId: number | string): Promise<{ cancelled?: boolean; running?: boolean }> {
  const { data } = await apiClient.post<{ cancelled?: boolean; running?: boolean }>(
    `/admin/emails/${encodeURIComponent(String(emailId))}/change-2fa/cancel`
  )
  return data || {}
}

export async function getChange2FALog(emailId: number | string): Promise<Change2FALogResponse> {
  const { data } = await apiClient.get<Change2FALogResponse>(
    `/admin/emails/${encodeURIComponent(String(emailId))}/change-2fa/log`
  )
  return data || { logs: [] }
}

const emailsAPI = {
  list,
  get,
  importEmails,
  remove,
  clear,
  clearBatch,
  refresh,
  refreshAll,
  getKyon888Config,
  updateKyon888Config,
  checkKyon888CDK,
  reauthorizeEmail,
  batchReauthorizeEmails,
  change2FAEmail,
  cancelChange2FAEmail,
  getChange2FALog
}
export default emailsAPI
