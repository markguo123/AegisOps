import { describe, expect, it } from 'vitest'

import {
  computeContextUsage,
  formatUsagePercent,
  formatUsageTokens,
} from '@/utils/contextUsage'

/** §12.2 验收示例：总量 95,232、已用 54,775 → 57.5%、剩余 40,457。 */
const sample = { window: 99_328, output_reserve: 4_096, input_estimate: 60_000, input_actual: 54_775 }

describe('computeContextUsage', () => {
  it('总量取可用输入预算，已用取同一份快照，剩余最低为零', () => {
    const usage = computeContextUsage(sample)
    expect(usage.valid).toBe(true)
    expect(usage.total).toBe(95_232)
    expect(usage.used).toBe(54_775)
    expect(usage.remaining).toBe(40_457)
    expect(usage.estimated).toBe(false)
    expect(formatUsagePercent(usage.percent)).toBe('57.5%')
  })

  it('缺少网关计量时用本地估算并标记估算', () => {
    const usage = computeContextUsage({ window: 99_328, output_reserve: 4_096, input_estimate: 54_775 })
    expect(usage.estimated).toBe(true)
    expect(usage.used).toBe(54_775)
    expect(formatUsagePercent(usage.percent)).toBe('57.5%')
  })

  it('超出预算时剩余为零，使用率如实大于 100%', () => {
    const usage = computeContextUsage({ ...sample, input_actual: 120_000 })
    expect(usage.remaining).toBe(0)
    expect(usage.percent).toBeGreaterThan(100)
  })

  it('无快照 / 网关不可用 / 预算非正时无有效总量', () => {
    for (const budget of [
      undefined,
      null,
      { ...sample, unavailable: true },
      { window: 4_096, output_reserve: 4_096, input_estimate: 10 },
    ]) {
      const usage = computeContextUsage(budget)
      expect(usage.valid).toBe(false)
      expect(usage.percent).toBeNull()
    }
  })
})

describe('使用量格式化', () => {
  it('百分比保留一位小数，整数不拖尾零，无效显示占位符', () => {
    expect(formatUsagePercent(57.516)).toBe('57.5%')
    expect(formatUsagePercent(25)).toBe('25%')
    expect(formatUsagePercent(100)).toBe('100%')
    expect(formatUsagePercent(null)).toBe('—')
  })

  it('Token 数值千位分隔并标注单位，估算值标「约」', () => {
    expect(formatUsageTokens(40_457)).toBe('40,457 tokens')
    expect(formatUsageTokens(54_775, true)).toBe('约 54,775 tokens')
    expect(formatUsageTokens(null)).toBe('—')
  })
})