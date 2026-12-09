import { mount } from '@vue/test-utils'
import { describe, expect, it } from 'vitest'

import ProcessStep from '../ProcessStep.vue'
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

function mountStep(item: TurnItem) {
  return mount(ProcessStep, { props: { item, turnKey: 't1', sessionId: 's1' } })
}

/**
 * v-show 开关断言用内联 display：jsdom 的 getComputedStyle 在先调用过
 * isVisible 后会缓存旧值，isVisible() 在切换后不可靠（真实浏览器无此问题）。
 */
function detailOpen(wrapper: ReturnType<typeof mountStep>): boolean {
  return (wrapper.find('.step-detail').element as HTMLElement).style.display !== 'none'
}

describe('ProcessStep（§12.1 步骤行）', () => {
  it('技能动作按检索/使用区分，使用技能显示技能名', () => {
    const search = mountStep(toolItem({ key: 'c1', name: 'list_skills', summary: '已启用 Skill 3 个' }))
    expect(search.get('.step-label').text()).toBe('查询技能')
    expect(search.get('.step-summary').text()).toContain('已启用 Skill 3 个')

    const use = mountStep(
      toolItem({ key: 'c2', name: 'fetch_skill', params: { name: '集群诊断' }, summary: '已加载' }),
    )
    expect(use.get('.step-label').text()).toBe('使用技能')
    expect(use.get('.step-summary').text()).toContain('集群诊断')
  })

  it('分析步骤展示面向用户的进展首行，长文本截断', () => {
    const wrapper = mountStep({
      type: 'reasoning',
      data: { key: 'r1', text: '\n正在核对集群数量\n细节第二行', streaming: true, done: false },
    })
    expect(wrapper.get('.step-label').text()).toBe('分析')
    expect(wrapper.get('.step-summary').text()).toBe('· 正在核对集群数量')

    const long = mountStep({
      type: 'reasoning',
      data: { key: 'r2', text: '长'.repeat(120), streaming: false, done: true },
    })
    expect(long.get('.step-summary').text()).toBe(`· ${'长'.repeat(80)}…`)
  })

  it('执行中与失败摘要来自真实状态，异常步骤默认展开详情', async () => {
    const running = mountStep(toolItem({ status: 'running', ok: false, summary: '' }))
    expect(running.get('.step-summary').text()).toContain('执行中…')
    expect(detailOpen(running)).toBe(false)

    const failed = mountStep(
      toolItem({ status: 'error', ok: false, summary: '', error: 'RBAC 拒绝' }),
    )
    expect(failed.get('.step-summary').text()).toContain('RBAC 拒绝')
    expect(detailOpen(failed)).toBe(true)

    await failed.get('.step-row').trigger('click')
    expect(detailOpen(failed)).toBe(false)
    expect(failed.get('.step-row').attributes('aria-expanded')).toBe('false')
  })

  it('锚点用 turnKey + 条目 key，详情收起时仍保留 DOM 顺序', async () => {
    const wrapper = mountStep(toolItem())
    expect(wrapper.get('.process-step').attributes('id')).toBe('step-t1-call-1')
    expect(detailOpen(wrapper)).toBe(false)
    expect(wrapper.find('.toolcard').exists()).toBe(true)
    await wrapper.get('.step-row').trigger('click')
    expect(detailOpen(wrapper)).toBe(true)
    expect(wrapper.get('.step-row').attributes('aria-expanded')).toBe('true')
  })
})