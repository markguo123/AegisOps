import request from './request'

export interface CatalogEntry {
  entryId: string
  name: string
  environment: string
  purpose: string
  instructions: string
  version: number
}
export interface CatalogConfiguration extends CatalogEntry {
  enabled: boolean
}
export type Capability = 'diagnose' | 'operate' | 'exec'
/** IdentitySnapshot 是操作当时的账号快照；旧记录可能没有。 */
export interface IdentitySnapshot {
  userId: string
  username: string
  displayName?: string
  source?: string
  at: string
}
export interface AccessRequestInput {
  entryId: string
  catalogVersion: number
  clusterName: string
  namespace: string
  application: string
  environment: string
  team: string
  capabilities: Capability[]
  durationDays: number
  // longTerm 为 true 时不设到期时间，durationDays 必须为 0。
  longTerm?: boolean
  reason: string
}
export interface AccessRequest {
  id: string
  applicant?: IdentitySnapshot
  input: AccessRequestInput
  target?: { name: string; namespace: string }
  actions: string[]
  status: string
  version: number
  createdAt: string
  updatedAt: string
  timeline: {
    version: number
    event: string
    status: string
    note: string
    at: string
    actor?: IdentitySnapshot
  }[]
  approval?: {
    clusterId: string
    namespace: string
    actions: string[]
    expiresAt?: string | null
    longTerm?: boolean
  }
}
export interface MyAccess {
  clusterId: string
  name: string
  rules: {
    scopeType: string
    namespaces: string[]
    actions: string[]
    expiresAt?: string | null
    grantId: string
  }[]
  namespaces: { namespace: string; capabilities: { id: Capability; expiresAt: string | null }[] }[]
}
export interface RequestCapabilities {
  requestsEnabled?: boolean
  canApply: boolean
  canConfigureCatalog: boolean
  defaultDurationDays: number
  maxDurationDays: number
  requestCapabilities: Capability[]
}
async function data<T>(call: ReturnType<typeof request<T>>): Promise<T> {
  const result = await call
  if (result.data == null) throw new Error('服务未返回数据，请重试')
  return result.data
}
export const accessCatalog = (q = '', offset = 0) =>
  data(request<CatalogEntry[]>('/access-catalog', { filters: { q, offset, limit: 20 } }))
export const catalogConfiguration = (id: string) =>
  data(request<CatalogConfiguration>(`/clusters/${encodeURIComponent(id)}/access-catalog`))
export const saveCatalog = (
  id: string,
  value: Omit<CatalogConfiguration, 'entryId' | 'version'>,
  expectedVersion: number,
) =>
  data(
    request<CatalogConfiguration>(`/clusters/${encodeURIComponent(id)}/access-catalog`, {
      method: 'PUT',
      body: { ...value, expectedVersion },
    }),
  )
export const myAccess = () => data(request<MyAccess[]>('/me/access'))
export const requestCapabilities = () => data(request<RequestCapabilities>('/me/capabilities'))
export const myRequests = (offset = 0) =>
  data(request<AccessRequest[]>('/me/access-requests', { filters: { offset, limit: 20 } }))
export const myRequest = (id: string) =>
  data(request<AccessRequest>(`/me/access-requests/${encodeURIComponent(id)}`))
export const submitAccessRequest = (input: AccessRequestInput, key: string) =>
  data(
    request<AccessRequest>('/access-requests', {
      method: 'POST',
      body: input,
      headers: { 'Idempotency-Key': key },
    }),
  )
export const actOnRequest = (
  id: string,
  expectedVersion: number,
  action: 'supplement' | 'confirm' | 'withdraw',
  input?: AccessRequestInput,
) =>
  data(
    request<AccessRequest>(`/me/access-requests/${encodeURIComponent(id)}/actions`, {
      method: 'POST',
      body: { expectedVersion, action, ...(input ? { input } : {}) },
    }),
  )

export interface AdminAccessRequest {
  maxDurationDays?: number
  maxExpiresAt?: string
  canApproveLongTerm?: boolean
  currentApplicant?: IdentitySnapshot
  applicantSnapshotMissing?: boolean
  grantState?: string
  request: AccessRequest
  applicantId: string
  clusterId: string
  coveredActions: string[]
  missingActions: string[]
}
export interface RequestDecision {
  action: 'resolve' | 'request_info' | 'approve' | 'reject'
  expectedVersion: number
  note: string
  clusterId?: string
  publicName?: string
  namespace?: string
  capabilities?: Capability[]
  durationDays?: number
  longTerm?: boolean
}
export const reviewQueue = (offset = 0) =>
  data(request<AdminAccessRequest[]>('/access-requests', { filters: { offset, limit: 20 } }))
export interface AdminRequestSearch {
  q?: string
  status?: string
  from?: string
  to?: string
  offset?: number
}
export const reviewHistory = (filter: AdminRequestSearch = {}) =>
  data(
    request<AdminAccessRequest[]>('/access-requests', {
      filters: {
        view: 'all',
        q: filter.q,
        status: filter.status,
        from: filter.from,
        to: filter.to,
        offset: filter.offset ?? 0,
        limit: 20,
      },
    }),
  )
export const reviewRequest = (id: string) =>
  data(request<AdminAccessRequest>(`/access-requests/${encodeURIComponent(id)}`))
export const decideRequest = (id: string, key: string, body: RequestDecision) =>
  data(
    request<AdminAccessRequest>(`/access-requests/${encodeURIComponent(id)}/decisions`, {
      method: 'POST',
      headers: { 'Idempotency-Key': key },
      body,
    }),
  )
export interface AccessNotification {
  id: string
  requestId: string
  event: string
  createdAt: string
}
export const accessNotifications = () =>
  data(request<AccessNotification[]>('/me/access-notifications'))

export const capabilityLabels: Record<Capability, string> = {
  diagnose: '查看与诊断',
  operate: '创建与运维',
  exec: '容器内诊断',
}
/** durationLabel 统一「长期使用 / N 天」口径，避免各页面各写一套。 */
export function durationLabel(longTerm?: boolean, days?: number): string {
  return longTerm ? '长期使用' : `${days ?? 0} 天`
}
export const requestStatus: Record<string, string> = {
  pending_location: '待定位',
  pending_confirmation: '待本人确认',
  pending_review: '待审批',
  needs_info: '待补充',
  approved: '已批准',
  rejected: '已拒绝',
  withdrawn: '已撤回',
}
export const isRequestOpen = (status: string) =>
  ['pending_location', 'pending_confirmation', 'pending_review', 'needs_info'].includes(status)
export function requestActions(capabilities: Capability[]): string[] {
  return [
    'read',
    ...(capabilities.includes('diagnose') ? ['logs'] : []),
    ...(capabilities.some((c) => c === 'operate' || c === 'exec') ? ['operate'] : []),
    ...(capabilities.includes('exec') ? ['exec'] : []),
  ]
}
