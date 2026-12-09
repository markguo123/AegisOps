/**
 * V4 P3 D8 生产指标看板 API（后端 `internal/server/chat_metrics.go`）。
 * 鉴权全在后端：仅管理员（"*"）可读；前端菜单只是显隐。
 */
import { apiGet } from './request'

export interface ChatMetrics {
  since: string
  turns: number
  zeroDeliveryRate: number
  boundaryShare: number
  avgToolCalls: number
  synonymRetryRate: number
  approvalWaitAvgMs: number
  truncationRate: number
  continueShare: number
}

export async function fetchChatMetrics(window = '24h'): Promise<ChatMetrics> {
  const env = await apiGet<ChatMetrics>('/chat/metrics', undefined, { window })
  if (!env.data) {
    throw new Error('指标数据为空')
  }
  return env.data
}