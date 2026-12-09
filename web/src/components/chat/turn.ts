import type { ChatTokenUsage, ChatTurnPlan } from '@/api/chat'
import type { ToolUiData } from './ToolCallCard.vue'
import type { ApprovalUiData } from './ApprovalCard.vue'

/**
 * 回合（Turn）展示模型：由 Chat reducer 的规范对象派生，供 TurnBlock 渲染。
 * 历史与实时共用同一份实体，不再有 hist:/live 两套 ID。
 */

export interface ReasoningUiData {
  key: string
  text: string
  streaming: boolean
  done: boolean
}

export interface ReportUiData {
  key: string
  text: string
  streaming: boolean
  done: boolean
  /** final = 最终回答；commentary = 过程说明（不冒充结论）。 */
  purpose?: 'final' | 'commentary'
}

export interface QuestionUiData {
  key: string
  interactionId: string
  sessionId: string
  turnId: string
  prompt: string
  options: Array<{ id: string; label: string; impact?: string; recommended?: boolean }>
  status: string
  expiresAt?: string
  answer?: string
}

export interface NoticeUiData {
  key: string
  severity: 'info' | 'warning' | 'error'
  code: string
  message: string
}

export type TurnItem =
  | { type: 'reasoning'; data: ReasoningUiData }
  | { type: 'tool'; data: ToolUiData }
  | { type: 'approval'; data: ApprovalUiData }
  | { type: 'question'; data: QuestionUiData }
  | { type: 'notice'; data: NoticeUiData }
  | { type: 'report'; data: ReportUiData }

export type TurnStatus =
  | 'pending'
  | 'running'
  | 'waiting'
  | 'completed'
  | 'failed'
  | 'canceled'

export interface TurnUiData {
  sessionId?: string
  key: string
  seq: number
  input: string
  status: TurnStatus
  /** 等待原因与真实 activity（只由事实产生）。 */
  waitReason?: string
  activity?: string
  error?: string
  token?: ChatTokenUsage | null
  startedAt?: string
  completedAt?: string
  /** §12.3 Agent 明确声明的任务进度清单；终态后随本轮消息保留最后状态。 */
  plan?: ChatTurnPlan
  items: TurnItem[]
}

/**
 * §12.1 动作标签：工具卡头部与「查看过程」步骤行共用同一份映射，
 * 保证实时过程与刷新后的历史标签一致（ADR-034：不在两处各判一套）。
 */
export const TOOL_ACTION_LABELS: Record<string, string> = {
  get_pods: '检查 Pod 状态', get_pod: '查看 Pod 详情', get_logs: '读取容器日志',
  get_resource: '查看资源详情', list_resources: '查询资源列表', diagnose_resource: '诊断资源',
  get_resources: '查询资源', get_statefulset: '查看 StatefulSet',
  get_secret_info: '检查 Secret 元数据', read_tool_result: '读取检查结果',
  kubectl: '执行集群命令', get_events: '查看集群事件',
  list_skills: '查询技能', fetch_skill: '使用技能',
}

export function toolActionLabel(name: string): string {
  return TOOL_ACTION_LABELS[name] ?? name
}

/** 单回合耗时（ms）。 */
export function turnDuration(turn: TurnUiData): number | null {
  const start = turn.startedAt ? new Date(turn.startedAt).getTime() : NaN
  const end = turn.completedAt ? new Date(turn.completedAt).getTime() : NaN
  if (Number.isNaN(start)) {
    return null
  }
  if (Number.isNaN(end)) {
    return Date.now() - start
  }
  return Math.max(0, end - start)
}

export function formatDuration(ms: number | null): string {
  if (ms === null || ms === undefined) {
    return ''
  }
  if (ms < 1000) {
    return `${Math.round(ms)}ms`
  }
  return `${(ms / 1000).toFixed(1)}s`
}
