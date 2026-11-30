import type { ChatMessage } from '@/api/sessions'
import type { ChatItem } from '@/api/chat'

/**
 * P7.5「分享 = 导出 Markdown」：把会话按时间顺序整理成可读的 `.md` 文本。
 *
 * 约束（见 `14-方案-前端体验优化-四期.md` §4）：
 * - 顺序固定为 提问 → 思考过程 → 工具调用 → 最终报告；
 * - 不新增后端接口，前端生成 Blob 下载；
 * - 内容沿用既有脱敏结果（后端已脱敏的 content/data 原样导出，本函数不引入任何新字段，
 *   也不去读 arguments/data 里的原始值，避免把未脱敏数据带进导出文件）。
 */
export interface ExportSessionMeta {
  id: string
  name?: string
  exportedAt?: Date
  model?: string
  timeline?: ChatItem[]
}

const approvalLabels: Record<string, string> = {
  pending: '待审批', approved: '已批准', rejected: '已拒绝',
  skipped: '已跳过', timed_out: '已超时', canceled: '已取消', invalidated: '已失效',
}

function approvalLines(items: ChatItem[]): string[] {
  const lines = ['## 审批记录（最近 30 轮）', '']
  const approvals = items.flatMap(item =>
    item.type === 'interaction' && item.interaction.kind === 'approval' && !item.interaction.secret
      ? [item.interaction]
      : [],
  )
  if (!approvals.length) return [...lines, '该范围内无可导出的审批记录。', '']
  const field = (label: string, value?: string) => {
    if (value) lines.push(`- ${label}：${value.replace(/[\r\n]/g, ' ')}`)
  }
  for (const approval of approvals) {
    field('审批 ID', approval.interaction_id)
    field('轮次 ID', approval.turn_id)
    field('工具调用 ID', approval.tool_call_id)
    for (const id of approval.tool_call_ids ?? []) field('工具调用 ID', id)
    field('状态', approvalLabels[approval.status] ?? '未记录')
    field('请求时间', approval.created_at)
    field('工具', approval.tool)
    field('风险', approval.risk)
    const target = approval.target
    if (target) field('目标', [target.cluster, target.namespace, target.kind, target.name].filter(Boolean).join(' / '))
    lines.push('')
  }
  return lines
}

function safeToolTarget(item: Extract<ChatItem, { type: 'tool' }>['tool']): string {
  if (item.target_summary) return item.target_summary.replace(/[\r\n]/g, ' ')
  if (!item.params || !['get_resource', 'list_resources', 'diagnose_resource', 'get_logs'].includes(item.name)) return ''
  try {
    const args = JSON.parse(item.params)
    if (!args || (typeof args.kind === 'string' && args.kind.toLowerCase() === 'secret')) return ''
    return ['namespace', 'kind', 'name', 'pod', 'container', 'instance'].flatMap(key => {
      const value = args[key]
      return typeof value === 'string' && /^[a-zA-Z0-9][a-zA-Z0-9.-]{0,252}$/.test(value)
        ? [`${key}=${value}`]
        : []
    }).join(', ')
  } catch {
    return ''
  }
}

function toolLine(message: ChatMessage, tool?: Extract<ChatItem, { type: 'tool' }>['tool']): string[] {
  const status = message.resultStatus === 'partial' ? '部分结果' : message.ok === false ? '失败' : message.ok === true ? '成功' : '未记录'
  const content = (message.content ?? '').replace(/<\/?untrusted_k8s_data\b[^>]*>/g, '').trim()
  const summary = (message.summary || content).trim().split('\n')[0].slice(0, 500)
  const lines = [`## 工具调用 · ${message.name ?? 'tool'}`, '', `- 状态：${status}`, `- 时间：${message.timestamp}`, summary ? `- 摘要：${summary}` : '']
  if (message.contractVersion) lines.push(`- 工具契约版本：${message.contractVersion}`)
  if (message.toolCallId) lines.push(`- 工具调用 ID：${message.toolCallId}`)
  if (tool?.approval_id) lines.push(`- 关联审批 ID：${tool.approval_id.replace(/[\r\n]/g, ' ')}`)
  if (tool && ['failed', 'denied', 'unknown'].includes(tool.status)) {
    const target = safeToolTarget(tool)
    if (target) lines.push(`- 请求目标：${target}`)
  }
  if (message.errorCode) lines.push(`- 错误码：${message.errorCode}`)
  if (message.durationMs !== undefined) lines.push(`- 耗时：${message.durationMs}ms`)
  if (message.risk) lines.push(`- 风险：${message.risk}`)
  // Dedicated persisted terminal fields share the backend's redacted contract.
  // Never serialize arbitrary arguments/data or ModelOnly properties.
  for (const [label, value] of [['命令', message.command], ['输出', message.stdout], ['错误输出', message.stderr]] as const) {
    if (value) lines.push('', `### ${label}`, '', ...value.split('\n').map(line => `    ${line}`))
  }
  if (message.exitCode !== undefined) lines.push('', `- 退出码：${message.exitCode}`)
  if (content && !message.stdout && content !== summary) lines.push('', ...content.split('\n').map(line => `    ${line}`))
  return [...lines, '']
}

export function buildSessionMarkdown(messages: ChatMessage[], meta: ExportSessionMeta): string {
  const at = meta.exportedAt ?? new Date()
  const lines: string[] = [
    `# ${meta.name?.trim() || 'AegisOps 会话'}`,
    '',
    `- 会话 ID：\`${meta.id}\``,
    `- 导出时间：${at.toISOString()}`,
  ]
  if (meta.model) {
    lines.push(`- 模型：\`${meta.model}\``)
  }
  lines.push('')
  const tools = new Map<string, Extract<ChatItem, { type: 'tool' }>['tool']>()
  for (const item of meta.timeline ?? []) {
    if (item.type === 'tool') tools.set(item.tool.tool_call_id, item.tool)
  }

  for (const message of messages) {
    if (message.role === 'user' && message.type === 'text') {
      lines.push('## 提问', '', message.content ?? '', '')
      continue
    }
    if (message.type === 'reasoning') {
      lines.push('## 思考过程', '', message.content ?? '', '')
      continue
    }
    if (message.role === 'tool' || message.type === 'tool-call-response') {
      lines.push(...toolLine(message, message.toolCallId ? tools.get(message.toolCallId) : undefined))
      continue
    }
    if (message.type === 'text') {
      lines.push('## 最终报告', '', message.content ?? '', '')
    }
  }

  if (meta.timeline) lines.push(...approvalLines(meta.timeline))
  return `${lines.join('\n').replace(/\n{3,}/g, '\n\n').trimEnd()}\n`
}

/** 文件名：`aegisops-<会话名>-<yyyyMMdd-HHmm>.md`（去掉文件系统非法字符）。 */
export function markdownFileName(name: string | undefined, at: Date = new Date()): string {
  const pad = (n: number): string => String(n).padStart(2, '0')
  const safe =
    (name ?? '')
      .trim()
      .replace(/[\\/:*?"<>|\s]+/g, '-')
      .replace(/^-+|-+$/g, '')
      .slice(0, 40) || 'session'
  return `aegisops-${safe}-${at.getFullYear()}${pad(at.getMonth() + 1)}${pad(at.getDate())}-${pad(at.getHours())}${pad(at.getMinutes())}.md`
}
