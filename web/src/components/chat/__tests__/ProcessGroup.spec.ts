import { mount } from '@vue/test-utils'
import { describe, expect, it } from 'vitest'

import ProcessGroup from '../ProcessGroup.vue'
import type { TurnItem } from '../turn'
import type { ToolUiData } from '../ToolCallCard.vue'

function toolItem(overrides: Partial<ToolUiData> = {}): TurnItem {
  return {
    type: 'tool',
    data: {
      key: 'call-1',
      name: 'get_pods',
      shortName: 'get',
      command: 'kubectl get pods -n demo',
      risk: 'low',
      status: 'done',
      ok: true,
      params: { namespace: 'demo' },
      result: null,
      raw: '',
      duration: 120,
      summary: 'pods=4',
      ...overrides,
    },
  }
}

const reasoning: TurnItem = {
  type: 'reasoning',
  data: { key: 'r1', text: '正在核对集群数量\n第二行细节', streaming: false, done: true },
}

describe('ProcessGroup（§12.1 查看过程）', () => {
  it('完成后收起为入口，展开后按发生顺序显示步骤行', async () => {
    const wrapper = mount(ProcessGroup, {
      props: { items: [reasoning, toolItem()], completed: true, failed: false, turnKey: 't1' },
    })
    expect(wrapper.text()).toContain('查看过程')
    expect(wrapper.text()).toContain('1 次工具调用')
    expect(wrapper.find('.process-step').exists()).toBe(false)

    await wrapper.get('.process-heading').trigger('click')
    const labels = wrapper.findAll('.step-label').map((node) => node.text())
    expect(labels).toEqual(['分析', '检查 Pod 状态'])
    expect(wrapper.text()).toContain('正在核对集群数量')
    expect(wrapper.text()).toContain('pods=4')
  })

  it('手动展开优先于完成态自动收起', async () => {
    const wrapper = mount(ProcessGroup, {
      props: { items: [reasoning], completed: true, failed: false, turnKey: 't1' },
    })
    await wrapper.get('.process-heading').trigger('click')
    expect(wrapper.find('.process-step').exists()).toBe(true)
    await wrapper.setProps({ completed: false })
    await wrapper.setProps({ completed: true })
    expect(wrapper.find('.process-step').exists()).toBe(true)
    await wrapper.get('.process-heading').trigger('click')
    expect(wrapper.find('.process-step').exists()).toBe(false)
  })

  it('运行中默认展开；中断与异常在入口上如实标注', async () => {
    const wrapper = mount(ProcessGroup, {
      props: { items: [reasoning], completed: false, failed: false, turnKey: 't1' },
    })
    expect(wrapper.find('.process-step').exists()).toBe(true)
    await wrapper.setProps({ completed: true, failed: true })
    expect(wrapper.text()).toContain('已中断')
    expect(wrapper.find('.process-step').exists()).toBe(true)

    await wrapper.setProps({ items: [toolItem({ status: 'error', ok: false })], failed: false })
    expect(wrapper.text()).toContain('1 项异常或受限')
    expect(wrapper.find('.process-step').exists()).toBe(false)
    await wrapper.get('.process-heading').trigger('click')
    expect(wrapper.find('.process-step').exists()).toBe(true)
  })
})