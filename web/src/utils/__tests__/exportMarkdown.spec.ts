import { describe, expect, it } from 'vitest'

import type { ChatMessage } from '@/api/sessions'
import { buildSessionMarkdown, markdownFileName } from '../exportMarkdown'

it('exports the target of a failed structured read without arbitrary arguments', () => {
  const markdown = buildSessionMarkdown([{
    role: 'tool', type: 'tool-call-response', toolCallId: 'call-1',
    name: 'get_logs', content: '', ok: false, timestamp: '2026-11-27T10:00:00Z',
  }], { id: 's', timeline: [{
    type: 'tool', item_order: 1,
    tool: {
      tool_call_id: 'call-1', turn_id: 'turn-1', name: 'get_logs',
      status: 'failed', revision: 1, item_order: 1,
      params: JSON.stringify({ namespace: 'apps', pod: 'worker-0', token: 'private-value' }),
      target_summary: 'namespace=apps, pod=worker-0',
    },
  }] })
  expect(markdown).toContain('请求目标：namespace=apps, pod=worker-0')
  expect(markdown).not.toContain('private-value')
})

it('exports approval decisions by tool call ID with allowlisted fields', () => {
  const markdown = buildSessionMarkdown([], { id: 's', timeline: [{
    type: 'interaction',
    item_order: 1,
    interaction: {
      interaction_id: 'approval-1', turn_id: 'turn-1', tool_call_id: 'call-1',
      tool_call_ids: ['call-2', 'call-3'],
      kind: 'approval', status: 'rejected', item_order: 1, revision: 2,
      target: { namespace: 'apps', kind: 'Deployment', name: 'worker' },
      command: 'sensitive-command', answer: 'sensitive-answer',
    },
  }] })
  expect(markdown).toContain('工具调用 ID：call-1')
  expect(markdown).toContain('工具调用 ID：call-2')
  expect(markdown).toContain('工具调用 ID：call-3')
  expect(markdown).toContain('已拒绝')
  expect(markdown).toContain('apps / Deployment / worker')
  expect(markdown).not.toContain('sensitive-')
})

const messages: ChatMessage[] = [
  { role: 'user', type: 'text', content: 'web 为什么不稳', timestamp: '2026-10-15T10:00:00Z' },
  { role: 'assistant', type: 'reasoning', content: '先看 Pod 列表', timestamp: '2026-10-15T10:00:01Z' },
  {
    role: 'tool',
    type: 'tool-call-response',
    name: 'get_pods',
    ok: true,
    content: '12 个 Pod，其中 1 个 CrashLoopBackOff',
    timestamp: '2026-10-15T10:00:02Z',
  },
  { role: 'assistant', type: 'text', content: '## 结论\n\nnginx 崩溃重启', timestamp: '2026-10-15T10:00:03Z' },
]

describe('buildSessionMarkdown（P7.5 导出）', () => {
  it('导出脱敏终端事实和错误，移除数据定界标签', () => {
    const md = buildSessionMarkdown([{ role: 'tool', type: 'tool-call-response', name: 'kubectl', ok: false, summary: '访问被拒绝', command: 'kubectl get pods -n other', stderr: 'forbidden', errorCode: 'SCOPE_DENIED', exitCode: 1, content: '<untrusted_k8s_data>\n访问被拒绝\n</untrusted_k8s_data>', timestamp: '2026-11-17T10:00:00Z', arguments: { token: 'never-export' }, data: { ModelOnly: 'never-export' } }], { id: 's' })
    expect(md).toContain('访问被拒绝')
    expect(md).toContain('kubectl get pods -n other')
    expect(md).toContain('SCOPE_DENIED')
    expect(md).toContain('forbidden')
    expect(md).not.toContain('untrusted_k8s_data')
    expect(md).not.toContain('never-export')
  })
  it('按 提问 → 思考 → 工具 → 报告 的顺序导出，并带上会话元信息', () => {
    const md = buildSessionMarkdown(messages, {
      id: '20261015-c851',
      name: 'default 体检',
      model: 'qwen-plus',
      exportedAt: new Date('2026-10-15T12:00:00Z'),
    })

    const order = ['# default 体检', '## 提问', '## 思考过程', '## 工具调用 · get_pods', '## 最终报告']
    let cursor = -1
    for (const marker of order) {
      const at = md.indexOf(marker)
      expect(at, `缺少 ${marker}`).toBeGreaterThan(-1)
      expect(at, `${marker} 顺序错误`).toBeGreaterThan(cursor)
      cursor = at
    }
    expect(md).toContain('- 会话 ID：`20261015-c851`')
    expect(md).toContain('- 模型：`qwen-plus`')
    expect(md).toContain('12 个 Pod，其中 1 个 CrashLoopBackOff')
  })

  it('工具失败时标注状态，且不导出原始参数/数据字段', () => {
    const md = buildSessionMarkdown(
      [
        {
          role: 'tool',
          type: 'tool-call-response',
          name: 'kubectl',
          ok: false,
          content: 'forbidden',
          arguments: { token: 'should-not-appear' },
          data: { secret: 'should-not-appear' },
          timestamp: '2026-10-15T10:00:02Z',
        },
      ],
      { id: 's1' },
    )
    expect(md).toContain('- 状态：失败')
    expect(md).not.toContain('should-not-appear')
  })
})

it('exports a partial result with its contract and safe evidence', () => {
  const md = buildSessionMarkdown([{
    role: 'tool',
    type: 'tool-call-response',
    name: 'get_resource',
    ok: true,
    resultStatus: 'partial',
    contractVersion: '4.0.5',
    content: '{"kind":"Pod","eventsError":"RBAC_DENIED"}',
    data: { ModelOnly: 'never-export' },
    timestamp: '2026-11-27T07:00:00Z',
  }], { id: 's1' })
  expect(md).toContain('- 状态：部分结果')
  expect(md).toContain('4.0.5')
  expect(md).toContain('RBAC_DENIED')
  expect(md).not.toContain('never-export')
})

describe('D8 回合终态导出', () => {
  it('导出终态原因码、finish_reason、工具调用数、Token 明细与上下文预算', () => {
    const md = buildSessionMarkdown([], {
      id: 's1',
      turns: [{
        turn_id: 'turn-1',
        session_id: 's1',
        status: 'done',
        usage: { prompt_tokens: 1200, completion_tokens: 300, total_tokens: 1500 },
        finish_reason: 'stop',
        terminal_reason: 'MAX_TOOL_CALLS',
        tool_calls: 30,
        context_budget: {
          window: 131072,
          output_reserve: 64000,
          input_estimate: 20000,
          input_actual: 18000,
          result_limit: 19660,
        },
        revision: 9,
      }],
    })
    expect(md).toContain('## 回合终态')
    expect(md).toContain('终态原因码：MAX_TOOL_CALLS')
    expect(md).toContain('finish_reason）：stop')
    expect(md).toContain('工具调用数：30')
    expect(md).toContain('输入 1200 / 输出 300 / 合计 1500')
    expect(md).toContain('窗口 131072')
    expect(md).toContain('单结果上限 19660')
  })

  it('V4 P3：导出 token 分项、失败分类、审批等待与配置快照', () => {
    const md = buildSessionMarkdown([], {
      id: 's1',
      turns: [{
        turn_id: 'turn-2',
        session_id: 's1',
        status: 'done',
        usage: { prompt_tokens: 100, completion_tokens: 20, total_tokens: 120, cached_tokens: 64, reasoning_tokens: 8 },
        tool_calls: 4,
        failure_counts: { SCOPE_DENIED: 1, TIMEOUT: 2 },
        approvals: 2,
        approval_wait_ms: 4500,
        truncated_tools: 1,
        synonym_retries: 1,
        config_snapshot: '{"model":"qwen-plus"}',
        revision: 1,
      }],
    })
    expect(md).toContain('缓存命中 64')
    expect(md).toContain('思考 8')
    expect(md).toContain('失败分类计数：SCOPE_DENIED×1 / TIMEOUT×2')
    expect(md).toContain('真人审批：2 次，累计等待 4.5s')
    expect(md).toContain('被截断的工具结果：1')
    expect(md).toContain('被拦截的同参重试：1')
    expect(md).toContain('配置快照：{"model":"qwen-plus"}')
  })

  it('boundary 工具导出为「平台边界（命令未被执行）」而非失败', () => {
    const md = buildSessionMarkdown([{
      role: 'tool', type: 'tool-call-response', name: 'kubectl', ok: false,
      resultClass: 'boundary', errorCode: 'POLICY_DENIED',
      content: '命令未被执行，也未提交或排队审批', timestamp: '2026-12-09T10:00:00Z',
    }], { id: 's1' })
    expect(md).toContain('- 状态：平台边界（命令未被执行）')
    expect(md).not.toContain('- 状态：失败')
  })
})

describe('markdownFileName', () => {
  it('生成 aegisops-<会话名>-<时间>.md 并过滤非法字符', () => {
    expect(markdownFileName('default 体检 / prod:01', new Date('2026-10-15T09:05:00'))).toBe(
      'aegisops-default-体检-prod-01-20261015-0905.md',
    )
    expect(markdownFileName('', new Date('2026-10-15T09:05:00'))).toBe('aegisops-session-20261015-0905.md')
  })
})
