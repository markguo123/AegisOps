import { mount } from '@vue/test-utils'
import { describe, expect, it } from 'vitest'

import ContextUsagePanel from '@/components/chat/ContextUsagePanel.vue'

const budget = { window: 99_328, output_reserve: 4_096, input_estimate: 60_000, input_actual: 54_775 }

describe('ContextUsagePanel（§12.2 上下文使用量）', () => {
  it('按验收示例展示百分比、进度条与总量/已用/剩余', () => {
    const wrapper = mount(ContextUsagePanel, { props: { budget, running: true } })
    expect(wrapper.get('.usage-title').text()).toBe('上下文使用量')
    expect(wrapper.get('.usage-percent').text()).toBe('57.5%')
    expect(wrapper.get('[role="progressbar"]').attributes('aria-valuenow')).toBe('58')
    const rows = wrapper.findAll('.usage-row').map((row) => row.text())
    expect(rows[0]).toContain('95,232 tokens')
    expect(rows[1]).toContain('54,775 tokens')
    expect(rows[2]).toContain('40,457 tokens')
    expect(wrapper.text()).toContain('网关计量')
    expect(wrapper.text()).not.toContain('上次请求快照')
  })

  it('估算值标「约」，非运行态提示为上次请求快照', () => {
    const wrapper = mount(ContextUsagePanel, {
      props: { budget: { window: 99_328, output_reserve: 4_096, input_estimate: 54_775 } },
    })
    expect(wrapper.get('.usage-percent').text()).toBe('约 57.5%')
    expect(wrapper.text()).toContain('约 54,775 tokens')
    expect(wrapper.text()).toContain('本地估算')
    expect(wrapper.text()).toContain('上次请求快照')
  })

  it('缺少有效总量时百分比与剩余显示占位符，进度条空态', () => {
    const wrapper = mount(ContextUsagePanel, { props: { budget: undefined } })
    expect(wrapper.get('.usage-percent').text()).toBe('—')
    expect(wrapper.findAll('.usage-row dd').every((node) => node.text() === '—')).toBe(true)
    expect(wrapper.get('.usage-fill').attributes('style')).toContain('0%')
    expect(wrapper.get('[role="progressbar"]').attributes('aria-valuenow')).toBeUndefined()
    expect(wrapper.text()).toContain('暂无可展示的请求预算')
  })

  it('接近与超出预算时切换警示色调', async () => {
    const wrapper = mount(ContextUsagePanel, {
      props: { budget: { ...budget, input_actual: 90_000 } },
    })
    expect(wrapper.get('.context-usage').classes()).toContain('warn')
    await wrapper.setProps({ budget: { ...budget, input_actual: 120_000 } })
    expect(wrapper.get('.context-usage').classes()).toContain('danger')
    expect(wrapper.text()).toContain('0 tokens')
  })
})