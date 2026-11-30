import type { ChatContextBudget } from '@/api/chat'

/**
 * §12.2 上下文使用量：把同一份预算快照换算成「总量 / 已用 / 剩余」。
 * 总量 = 可用输入预算（window - output_reserve），与使用率分母同源；
 * 已用优先取网关计量（input_actual），缺失时取本地估算（input_estimate）
 * 并标记为估算值；剩余 = 总量 - 已用，最低为零。
 */
export interface ContextUsage {
  /** 是否存在可展示的有效总量（无快照 / 网关不可用 / 预算非正时为 false）。 */
  valid: boolean
  total: number
  used: number
  remaining: number
  /** 使用率（0-100 之外不做裁剪，超出预算时如实展示）；无效时为 null。 */
  percent: number | null
  /** 已用与百分比来自本地估算，展示时须标「约」。 */
  estimated: boolean
  window: number
  outputReserve: number
}

export function computeContextUsage(
  sample: ChatContextBudget | null | undefined,
): ContextUsage {
  const window = Math.max(0, sample?.window ?? 0)
  const outputReserve = Math.max(0, sample?.output_reserve ?? 0)
  const total = Math.max(0, window - outputReserve)
  const actual = sample?.input_actual
  const estimated = actual == null
  const used = Math.max(0, actual ?? sample?.input_estimate ?? 0)
  const valid = Boolean(sample) && !sample?.unavailable && total > 0
  return {
    valid,
    total,
    used,
    remaining: Math.max(0, total - used),
    percent: valid ? (100 * used) / total : null,
    estimated,
    window,
    outputReserve,
  }
}

/** 百分比：保留一位小数（57.5%），整数不拖尾零；无效时显示占位符。 */
export function formatUsagePercent(percent: number | null): string {
  if (percent === null || !Number.isFinite(percent)) return '—'
  const rounded = Math.round(percent * 10) / 10
  return Number.isInteger(rounded) ? `${rounded}%` : `${rounded.toFixed(1)}%`
}

/** Token 数值：千位分隔符 + 单位；估算值前置「约」。 */
export function formatUsageTokens(value: number | null, estimated = false): string {
  if (value === null || !Number.isFinite(value)) return '—'
  const text = `${Math.round(value).toLocaleString('en-US')} tokens`
  return estimated ? `约 ${text}` : text
}