import { mount } from '@vue/test-utils'
import { describe, expect, it } from 'vitest'

import type { ChatInteraction, ChatTurn, ChatTurnPlan } from '@/api/chat'
import TaskStatusBar from '@/components/chat/TaskStatusBar.vue'

const turn: ChatTurn = {
  turn_id: 'turn',
  session_id: 'session',
  input: '检查 Pod',
  status: 'running',
  usage: { prompt_tokens: 0, completion_tokens: 0, total_tokens: 0 },
  revision: 1,
}

const plan: ChatTurnPlan = {
  turn_id: turn.turn_id,
  revision: 1,
  items: [
    { id: 'p1', title: '确认哪些 Pod 在重启', status: 'done' },
    { id: 'p2', title: '检查上一次退出原因和容器日志', status: 'running' },
    { id: 'p3', title: '对照本次发布变更', status: 'pending' },
  ],
}

const approval: ChatInteraction = {
  interaction_id: 'approval-1',
  turn_id: turn.turn_id,
  tool_call_id: 'one',
  kind: 'approval',
  status: 'pending',
  item_order: 2,
  revision: 1,
}

describe('TaskStatusBar（§12.3 待办样式任务进度）', () => {
  it('有明确计划时收起显示当前项与完成计数，展开显示待办清单', async () => {
    const wrapper = mount(TaskStatusBar, {
      props: { turn: { ...turn, plan }, pending: null, stopping: false },
    })
    expect(wrapper.text()).toContain('正在检查上一次退出原因和容器日志 · 已完成 1/3')
    expect(wrapper.find('.plan-checklist').exists()).toBe(false)

    await wrapper.get('.task-trigger').trigger('click')
    const panel = wrapper.get('.plan-checklist')
    expect(panel.text()).toContain('任务进度')
    expect(panel.text()).toContain('已完成 1/3')
    const rows = panel.findAll('li')
    expect(rows).toHaveLength(3)
    expect(rows[0].text()).toContain('已完成')
    expect(rows[0].text()).toContain('确认哪些 Pod 在重启')
    expect(rows[1].text()).toContain('进行中')
    expect(rows[2].text()).toContain('待处理')

    await wrapper.get('.task-action.stop').trigger('click')
    expect(wrapper.emitted('stop')).toHaveLength(1)
  })

  it('计划更新保留已完成项，同一目标多次工具调用仍是一项', async () => {
    const wrapper = mount(TaskStatusBar, {
      props: { turn: { ...turn, plan }, pending: null, stopping: false },
    })
    await wrapper.setProps({
      turn: {
        ...turn,
        plan: {
          ...plan,
          revision: 2,
          items: [
            { id: 'p1', title: '确认哪些 Pod 在重启', status: 'done' },
            { id: 'p2', title: '检查上一次退出原因和容器日志', status: 'done' },
            { id: 'p3', title: '对照本次发布变更', status: 'running' },
          ],
        },
      },
    })
    expect(wrapper.text()).toContain('正在对照本次发布变更 · 已完成 2/3')
  })

  it('无计划（只有工具调用记录）与空闲时整条隐藏，不占空栏', () => {
    const noPlan = mount(TaskStatusBar, {
      props: { turn, pending: null, stopping: false },
    })
    expect(noPlan.find('.task-status').exists()).toBe(false)

    const idle = mount(TaskStatusBar, {
      props: { turn: undefined, pending: null, stopping: false },
    })
    expect(idle.find('.task-status').exists()).toBe(false)
  })

  it('终态移除底栏（清单随消息保留由 TurnBlock 负责）', () => {
    const wrapper = mount(TaskStatusBar, {
      props: { turn: { ...turn, status: 'done', plan }, pending: null, stopping: false },
    })
    expect(wrapper.find('.task-status').exists()).toBe(false)
  })

  it('等待确认优先显示等待原因，无论有无计划都可定位确认卡', async () => {
    const wrapper = mount(TaskStatusBar, {
      props: {
        turn: { ...turn, status: 'waiting', wait_reason: 'approval', plan },
        pending: approval,
        stopping: false,
      },
    })
    expect(wrapper.text()).toContain('等待确认')
    expect(wrapper.text()).not.toContain('已完成 1/3')
    expect(wrapper.find('.task-action.stop').exists()).toBe(false)
    await wrapper.get('.task-action.locate').trigger('click')
    expect(wrapper.emitted('locate')).toEqual([['approval-1']])

    // 有计划时等待态仍可展开核对清单
    await wrapper.get('.task-trigger').trigger('click')
    expect(wrapper.get('.plan-checklist').text()).toContain('待处理')

    // 无计划时等待态同样显示（不依赖计划存在）
    const noPlan = mount(TaskStatusBar, {
      props: {
        turn: { ...turn, status: 'waiting', wait_reason: 'question' },
        pending: { ...approval, kind: 'question' },
        stopping: false,
      },
    })
    expect(noPlan.text()).toContain('等待补充信息')
    expect(noPlan.get('.task-action.locate').text()).toBe('去回答')
    expect(noPlan.find('.task-trigger').element.tagName).toBe('SPAN')
  })

  it('敏感读取等待显示等待读取确认', () => {
    const wrapper = mount(TaskStatusBar, {
      props: {
        turn: { ...turn, status: 'waiting', wait_reason: 'secret' },
        pending: { ...approval, operation: 'secret.read' },
        stopping: false,
      },
    })
    expect(wrapper.text()).toContain('等待读取确认')
  })

  it('停止请求在途时保留任务栏并禁用重复停止', () => {
    const wrapper = mount(TaskStatusBar, {
      props: { turn: { ...turn, plan }, pending: null, stopping: true },
    })
    expect(wrapper.text()).toContain('正在停止…')
    expect(wrapper.get('.task-action.stop').attributes('disabled')).toBeDefined()
  })
})