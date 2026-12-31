<script setup lang="ts">
import { apiPost } from '@/api/request'
import DiagnosticMemories from './DiagnosticMemories.vue'
import { parseDiagnosticMemoryDraft, type DiagnosticMemoryDraft } from './diagnosticMemoryDraft'
import { computed, nextTick, onMounted, onUnmounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { ElMessage, ElMessageBox } from 'element-plus'
import { ChatDotRound, RefreshRight } from '@element-plus/icons-vue'

import { fetchTimeline } from '@/api/chat'
import type { SessionSummary } from '@/api/sessions'
import { branchSession, getBranchOrigin, listChatModels, type BranchOrigin } from '@/api/sessions'
import {
  answerInteraction,
  approveRun,
  cancelRun,
  createSession,
  getSession,
  deleteSession,
  listSessions,
  pinSession,
  renameSession,
  sendMessage,
} from '@/api/sessions'
import ConversationList from '@/components/chat/ConversationList.vue'
import MessageTimeline from '@/components/chat/MessageTimeline.vue'
import ComposerBox from '@/components/chat/ComposerBox.vue'
import TaskStatusBar from '@/components/chat/TaskStatusBar.vue'
import TokenUsageBadge from '@/components/chat/TokenUsageBadge.vue'
import ContextUsagePanel from '@/components/chat/ContextUsagePanel.vue'
import { computeContextUsage, formatUsagePercent } from '@/utils/contextUsage'
import {useClusterAccess} from '@/composables/useClusterAccess'
import { buildSessionMarkdown, markdownFileName } from '@/utils/exportMarkdown'
import { useChatStream, type StreamStatus } from '@/composables/useChatStream'
import { useAuthStore } from '@/stores/auth'
import { sessionStateTone } from '@/utils/format'
import { canDecideApproval, hasPermission, PERM, permissionsOf } from '@/utils/permission'
import type { Skill } from '@/api/types'

const ACTIVE_SESSION_KEY = 'aegisops_active_session'

const sessions = ref<SessionSummary[]>([])
const loading = ref(false)
const activeId = ref<string | null>(sessionStorage.getItem(ACTIVE_SESSION_KEY))
const stream = useChatStream()

const input = ref('')
const sending = ref(false)
const modelOptions = ref<string[]>([])
const modelLabels = ref<Record<string, string>>({})
const selectedModel = ref('')
const nextModel = computed(() => selectedModel.value || modelOptions.value[0] || '')
async function refreshModels() {
  try {
    const models = await listChatModels()
    modelOptions.value = models.map(model => model.id)
    modelLabels.value = Object.fromEntries(models.map(model => [model.id, model.name || model.id]))
    if (!modelOptions.value.includes(selectedModel.value)) selectedModel.value = ''
  } catch {
    modelOptions.value = []
  }
}
const latestTurn = computed(() => {
  const turns = stream.turns.value
  const turn = turns[turns.length - 1]
  return turn?.session_id === activeId.value ? turn : undefined
})
const diagnosticMemories = ref<InstanceType<typeof DiagnosticMemories> | null>(null)
const memorySuggestion = computed(() => {
  const turn = latestTurn.value
  if (!turn || turn.status !== 'done') return
  const items = stream.items.value
  if (!items.some(item => item.type === 'tool' && item.tool.turn_id === turn.turn_id &&
    item.tool.status === 'succeeded')) return
  if (items.some(item => item.type === 'interaction' &&
    item.interaction.turn_id === turn.turn_id && item.interaction.kind === 'secret_read')) return
  const final = [...items].reverse().find(item => item.type === 'message' &&
    item.message.turn_id === turn.turn_id && item.message.role === 'assistant' &&
    item.message.purpose === 'final' && item.message.status === 'completed')
  if (final?.type !== 'message') return
  return parseDiagnosticMemoryDraft(final.message.parts
    .filter(part => part.type === 'text').map(part => part.text ?? '').join(''))
})
const reviewedMemoryTurn = ref('')
function reviewMemorySuggestion() {
  if (!diagnosticMemories.value) return
  diagnosticMemories.value.reviewSuggestion(memorySuggestion.value)
  reviewedMemoryTurn.value = latestTurn.value?.turn_id ?? ''
}

const contextBudget = computed(() => {
  const sample = latestTurn.value?.context_budget
  if (!stream.running.value && nextModel.value && sample?.model_id && sample.model_id !== nextModel.value) return undefined
  return sample
})
/** §12.2 使用量与触发按钮共用同一份快照换算，避免两处分母不一致。 */
const contextUsage = computed(() => computeContextUsage(contextBudget.value))
const contextPercent = computed(() => contextUsage.value.percent)
const stoppingSession = ref('')
const branchOrigin = ref<BranchOrigin | null>(null)
const branching = ref(false)
let pendingBranch: { sessionId: string; turnId: string; key: string } | undefined
const composerRef = ref<InstanceType<typeof ComposerBox> | null>(null)
const auth = useAuthStore()
const {clusters,refresh:loadScope, failed: scopeFailed}=useClusterAccess()
const historyFailed = ref(false)

/**
 * 未发送的通用草稿只保存在本页/本机内存，不创建服务端会话，也不占历史。
 * 首次发送时生成 draftId，作为创建与首发的同一个 Idempotency-Key：
 * 双击、丢响应重试、刷新后重试都复用它，由后端保证唯一会话与唯一首轮。
 */
interface GeneralDraft { key: string; sessionId?: string; clusterId?: string }

const GENERAL_DRAFT_KEY = 'aegisops_general_draft'
const GENERAL_DRAFT_ACTIVE = 'aegisops_general_draft_active'

function draftStorageKey(): string {
  return `${GENERAL_DRAFT_KEY}:${auth.user?.userId || 'anonymous'}`
}

function readGeneralDraft(): GeneralDraft | null {
  try {
    const raw = localStorage.getItem(draftStorageKey())
    if (!raw) return null
    const parsed = JSON.parse(raw) as Partial<GeneralDraft>
    if (typeof parsed.key !== 'string' || !parsed.key) return null
    return {
      key: parsed.key,
      clusterId: typeof parsed.clusterId === 'string' ? parsed.clusterId : undefined,
      sessionId: typeof parsed.sessionId === 'string' ? parsed.sessionId : undefined,
    }
  } catch {
    return null
  }
}

function persistGeneralDraft(): void {
  if (!generalDraft.value) {
    localStorage.removeItem(draftStorageKey())
    localStorage.removeItem(GENERAL_DRAFT_ACTIVE)
    return
  }
  localStorage.setItem(draftStorageKey(), JSON.stringify(generalDraft.value))
  localStorage.setItem(GENERAL_DRAFT_ACTIVE, '1')
}

const generalDraft = ref<GeneralDraft | null>(readGeneralDraft())

function newGeneralDraft(clusterId?: string): void {
  generalDraft.value = { key: newIdempotencyKey(), clusterId }
  persistGeneralDraft()
}

function clearGeneralDraft(): void {
  generalDraft.value = null
  persistGeneralDraft()
}

/** 仅当会话尚未进入历史列表时，用本地草稿摘要撑起当前会话（不伪造消息数）。 */
const draftSummary = computed<SessionSummary | null>(() => {
  const draft = generalDraft.value
  if (!draft?.sessionId || activeId.value !== draft.sessionId) return null
  if (sessions.value.some((session) => session.id === draft.sessionId)) return null
  return {
    id: draft.sessionId,
    name: '新会话',
    mode: draft.clusterId ? 'cluster' : 'general',
    clusterId: draft.clusterId,
    state: 'active',
    ownerId: auth.user?.userId,
    messageCount: 0,
    lastModified: new Date().toISOString(),
  }
})

const lastEnvironmentKey = () => `aegisops_chat_environment:${auth.user?.userId || 'anonymous'}`
const showClusterPicker = ref(false)
const clusterQuery = ref('')
const draftEnvironment = computed(() => generalDraft.value?.clusterId)
const environmentName = computed(() => {
  const id = activeSession.value?.clusterId || (!activeId.value ? draftEnvironment.value : undefined)
  return id ? clusterLabels.value[id] || '目标不可用' : '通用对话'
})
const shortcuts = [
  ['创建应用与服务', '为我的应用创建 Deployment 和 Service，请先确认镜像、端口和访问范围。'],
  ['排查应用故障', '帮我分析应用故障。我会提供脱敏后的日志、事件和配置。'],
  ['编写配置与脚本', '帮我编写配置或脚本，请先确认目标、运行环境、输入和输出。'],
  ['了解平台能力', '介绍 AegisOps 当前可用的功能，以及访问真实环境需要哪些权限。'],
]

function prefill(text: string): void {
  input.value = input.value.trim() ? `${input.value}\n\n${text}` : text
  void nextTick(() => composerRef.value?.focus())
}

function startDraft(clusterId?: string): void {
  showClusterPicker.value = false
  mobileDrawerOpen.value = false
  activeId.value = null
  sessionStorage.removeItem(ACTIVE_SESSION_KEY)
  sending.value = false
  input.value = ''
  newGeneralDraft(clusterId)
  void nextTick(() => composerRef.value?.focus())
}

const environmentChange = ref<{ clusterId?: string; sourceId: string | null; canPreview: boolean } | null>(null)
const summaryInput = ref('')
const summaryPreview = ref('')
const summaryBusy = ref(false)
const summaryError = ref('')
const showEnvironmentChange = ref(false)
const changingEnvironmentName = computed(() => {
  const id = environmentChange.value?.clusterId
  return id ? clusterLabels.value[id] || '目标不可用' : '通用对话'
})

function chooseEnvironment(clusterId?: string): void {
  if (submitting.value) return
  const current = activeId.value ? activeSession.value?.clusterId : draftEnvironment.value
  if ((!activeId.value || activeSession.value) && current === clusterId) {
    showClusterPicker.value = false
    localStorage.setItem(lastEnvironmentKey(), clusterId || '')
    return
  }
  if (!activeId.value && !input.value.trim()) {
    openEnvironmentDraft(clusterId)
    return
  }
  environmentChange.value = {
    clusterId,
    sourceId: activeId.value,
    canPreview: Boolean(clusterId && activeSession.value?.mode === 'general' &&
      activeSession.value.ownerId === auth.user?.userId && !recovering.value),
  }
  summaryInput.value = ''
  summaryPreview.value = ''
  summaryError.value = ''
  showClusterPicker.value = false
  showEnvironmentChange.value = true
}

function openEnvironmentDraft(clusterId?: string, summary = ''): void {
  localStorage.setItem(lastEnvironmentKey(), clusterId || '')
  showEnvironmentChange.value = false
  startDraft(clusterId)
  input.value = summary
}

async function previewEnvironmentSummary(confirm: boolean): Promise<void> {
  const change = environmentChange.value
  if (!change?.canPreview || !change.sourceId || change.sourceId !== activeId.value || recovering.value || summaryBusy.value) return
  summaryBusy.value = true
  summaryError.value = ''
  try {
    const response = await apiPost<{ summary: string }>(`/sessions/${encodeURIComponent(change.sourceId)}/environment-summary`, {
      clusterId: change.clusterId,
      summary: summaryInput.value,
      confirm,
    })
    if (!showEnvironmentChange.value || environmentChange.value !== change || activeId.value !== change.sourceId) return
    const summary = response.data?.summary
    if (!summary) throw new Error('服务器未返回摘要')
    if (confirm && summary === summaryPreview.value) openEnvironmentDraft(change.clusterId, summary)
    else summaryPreview.value = summary
  } catch (error) {
    summaryError.value = error instanceof Error ? error.message : '暂时无法处理摘要'
  } finally {
    summaryBusy.value = false
  }
}

const matchingClusters = computed(() => {
  const query = clusterQuery.value.trim().toLowerCase()
  return clusters.value.filter(c => c.name.toLowerCase().includes(query))
})

const CONVERSATIONS_KEY = 'aegisops_conversations_collapsed'
const conversationsCollapsed = ref(localStorage.getItem(CONVERSATIONS_KEY) === '1')
const mobileDrawerOpen = ref(false)
let drawerTrigger: HTMLElement | null = null

function drawerFocusTargets(): HTMLElement[] {
  const drawer = document.getElementById('chat-history-drawer')
  return [...(drawer?.querySelectorAll<HTMLElement>('button:not([disabled]), input:not([disabled]), select:not([disabled]), [tabindex="0"]') ?? [])]
    .filter(element => element.getClientRects().length > 0)
}

async function openMobileHistory(event: MouseEvent): Promise<void> {
  drawerTrigger = event.currentTarget as HTMLElement
  conversationsCollapsed.value = false
  mobileDrawerOpen.value = true
  await nextTick()
  drawerFocusTargets()[0]?.focus()
}

function keepDrawerFocus(event: KeyboardEvent): void {
  if (!mobileDrawerOpen.value) return
  const targets = drawerFocusTargets()
  const first = targets[0]
  const last = targets[targets.length - 1]
  const edge = event.shiftKey ? first : last
  if (edge && document.activeElement === edge) {
    event.preventDefault()
    const destination = event.shiftKey ? last : first
    destination?.focus()
  }
}

watch(mobileDrawerOpen, async (open) => {
  if (open) return
  await nextTick()
  drawerTrigger?.focus()
  drawerTrigger = null
})
watch(conversationsCollapsed, (collapsed) => {
  localStorage.setItem(CONVERSATIONS_KEY, collapsed ? '1' : '0')
})

const MENTION_RE = /@([a-zA-Z0-9][\w.-]*)/g

/**
 * 从输入中剥离已识别的 `@技能名` 引用：
 * - 命中的名称进入 skills 列表（后端强校验启停）；
 * - 未知 @ 串原样保留在查询中，避免误伤普通输入。
 */
function extractSkillMentions(
  query: string,
  skills: Skill[],
): { cleaned: string; names: string[] } {
  const names: string[] = []
  const spans: Array<[number, number]> = []
  for (const match of query.matchAll(MENTION_RE)) {
    const alias = match[1]
    const skill = skills.find((s) => s.name.toLowerCase() === alias.toLowerCase())
    if (!skill) {
      continue
    }
    if (!names.some((n) => n.toLowerCase() === skill.name.toLowerCase())) {
      names.push(skill.name)
    }
    spans.push([match.index, match.index + match[0].length])
  }
  if (spans.length === 0) {
    return { cleaned: query, names }
  }
  const parts: string[] = []
  let cursor = 0
  for (const [start, end] of spans) {
    parts.push(query.slice(cursor, start))
    cursor = end
  }
  parts.push(query.slice(cursor))
  return { cleaned: parts.join('').replace(/\s+/g, ' ').trim(), names }
}

const route = useRoute()
const router = useRouter()

const activeSession = computed(
  () => sessions.value.find((session) => session.id === activeId.value) ?? draftSummary.value,
)

/** 会话列表/审批卡展示集群名：ID 是稳定绑定，名称只是可读标签。 */
const clusterLabels = computed<Record<string, string>>(() => {
  const map: Record<string, string> = {}
  for (const cluster of clusters.value) {
    map[cluster.id] = cluster.name || cluster.id
  }
  return map
})

/** 当前会话绑定的集群（不是新会话目标选择器）。目标失效时明确标注，不回落。 */
const activeClusterName = computed(() => {
  const id = activeSession.value?.clusterId
  if (!id) return ''
  return clusterLabels.value[id] || `目标不可用（${id}）`
})

/** 当前会话创建者：管理员跨用户查看时也必须能明确看到归属。 */
const activeOwnerName = computed(() => {
  const sess = activeSession.value
  if (!sess) return ''
  if (sess.ownerName) return sess.ownerName
  if (sess.ownerId && sess.ownerId === auth.user?.userId) {
    return auth.user?.displayName || auth.user?.username || sess.ownerId
  }
  return sess.ownerId || ''
})

/** 仅用于提示“正在查看他人会话”，不代表审批或操作权限。 */
const viewingOthersSession = computed(
  () =>
    Boolean(auth.user?.userId) &&
    Boolean(activeSession.value?.ownerId) &&
    activeSession.value?.ownerId !== auth.user?.userId,
)

const showScopeWelcome = computed(() => {
  if (!activeSession.value) {
    return Boolean(generalDraft.value) && stream.turns.value.length === 0 && stream.items.value.length === 0
  }
  if (activeSession.value.messageCount > 0) {
    return false
  }
  return stream.turns.value.length === 0 && stream.items.value.length === 0
})

const scopeWelcome = computed(() => {
  if (activeSession.value?.mode === 'general' || (!activeSession.value && generalDraft.value && !draftEnvironment.value)) {
    return {
      title: '通用对话',
      hint: '可直接咨询或编写配置。需要访问真实环境时，可申请权限；生成内容不会自动执行。',
      tags: ['未连接集群', '不发起 Kubernetes 请求'],
    }
  }
  const c=clusters.value.find(c=>c.id===activeSession.value?.clusterId)
  return {title:c?'授权集群：'+c.name:'没有可用的集群授权',hint:'集群对象与命名空间分别授权，写操作需要确认。',tags:c?.access.rules.map(r=>(r.scopeType==='cluster'?'集群对象':r.namespaces?.join('、'))+'：'+r.actions.join('、'))??[]}

})

/** P2.9 审批操作显隐：只读角色不展示审批按钮（后端仍独立强校验）。 */
const canDecide = computed(() => canDecideApproval(auth.role) && activeSession.value?.ownerId===auth.user?.userId)

/** P3.8.4 @ 技能引用权限：仅具备 skill.read 时开启提示与回填。 */
const canUseSkills = computed(() => hasPermission(permissionsOf(auth.role), PERM.skillRead))

/** 会话级 Token：规范 Turn 用量的累计（覆盖语义，不重复相加）。 */
const recovering = computed(() => Boolean(activeId.value) && (!stream.snapshotReady.value || stream.status.value !== 'open'))
const submitting = ref(false)
const sessionToken = computed(() => stream.token.value)

const statusText = computed(() => {
  switch (stream.status.value) {
    case 'connecting':
      return '连接中'
    case 'open':
      return '已连接'
    case 'reconnecting':
      return `重连中（第 ${stream.reconnectAttempt.value} 次）`
    case 'closed':
    case 'idle':
    default:
      return '未连接'
  }
})

/** P7.6 流状态胶囊 tone：对齐全局 .state-pill.tone-*，替代 Element Plus 的扁平 tag。 */
function streamTone(status: StreamStatus): 'running' | 'done' | 'waiting' | 'idle' {
  switch (status) {
    case 'connecting':
      return 'running'
    case 'open':
      return 'done'
    case 'reconnecting':
      return 'waiting'
    case 'closed':
    case 'idle':
    default:
      return 'idle'
  }
}

async function loadSessions(): Promise<void> {
  loading.value = true
  historyFailed.value = false
  try {
    sessions.value = await listSessions()
    const draft = generalDraft.value
    if (draft?.sessionId && sessions.value.some((session) => session.id === draft.sessionId)) {
      // 首轮已入库并进入历史：本地草稿标识不再参与创建/首发重试。
      clearGeneralDraft()
    }
    if (activeId.value && !sessions.value.some((session) => session.id === activeId.value) &&
      generalDraft.value?.sessionId !== activeId.value) {
      activeId.value = null
      sessionStorage.removeItem(ACTIVE_SESSION_KEY)
    }
  } catch (error) {
    historyFailed.value = true
  } finally {
    loading.value = false
  }
}



function selectSession(id: string): void {
  if (submitting.value) return
  mobileDrawerOpen.value = false
  if (id === activeId.value) {
    // 同一会话重复点击按「重新订阅」处理：冷启动或断流后点一下就恢复，避免点击无反应。
    if (stream.sessionId.value === id) {
      void stream.reconnect()
    } else {
      void stream.connect(id)
    }
    return
  }
  input.value = ''
  activeId.value = id
  sessionStorage.setItem(ACTIVE_SESSION_KEY, id)
}

async function handleBranch(turnId: string) {
  const source = activeId.value
  if (!source || viewingOthersSession.value || branching.value || sending.value || stream.running.value) return
  branching.value = true
  try {
    await ElMessageBox.confirm('仅继承截至此回复的历史问答，不继承审批、执行状态或工具输出。新会话不会自动执行操作。', '开启新会话')
    if (activeId.value !== source) return
    if (pendingBranch?.sessionId !== source || pendingBranch?.turnId !== turnId) {
      pendingBranch = { sessionId: source, turnId, key: newIdempotencyKey() }
    }
    const result = await branchSession(source, turnId, pendingBranch.key)
    pendingBranch = undefined
    await loadSessions()
    selectSession(result.sessionId)
    ElMessage.success('已开启分支会话')
  } catch (error) {
    if (error !== 'cancel' && error !== 'close') {
      ElMessage.error(error instanceof Error ? error.message : '创建分支失败')
    }
  } finally {
    branching.value = false
  }
}

function openBranchSource() {
  const origin = branchOrigin.value
  if (origin) openMemorySource(origin.sessionId, origin.turnId)
}

function openMemorySource(sessionId: string, turnId: string) {
  if (!sessions.value.some(session => session.id === sessionId && session.state !== 'restricted')) {
    ElMessage.warning('来源会话不可访问')
    return
  }
  const element = activeId.value === sessionId ? document.getElementById(`turn-${turnId}`) : null
  if (element) {
    element.scrollIntoView({ block: 'center' })
    return
  }
  selectSession(sessionId)
  const stop = watch(
    () => stream.turns.value.some(turn => turn.session_id === sessionId && turn.turn_id === turnId),
    (ready) => {
      if (ready) {
        document.getElementById(`turn-${turnId}`)?.scrollIntoView({ block: 'center' })
        stop()
      }
    }, { flush: 'post' },
  )
  window.setTimeout(stop, 5000)
}

function handleReconnect(): void {
  if (!activeId.value) {
    return
  }
  if (stream.sessionId.value === activeId.value) {
    void stream.reconnect()
  } else {
    void stream.connect(activeId.value)
  }
}

function handleCreate(): void {
  if (submitting.value) return
  const recent = localStorage.getItem(lastEnvironmentKey())
  startDraft(clusters.value.find((cluster) => cluster.id === recent)?.id)
}

async function handleRename(payload: { id: string; name: string }): Promise<void> {
  try {
    await renameSession(payload.id, payload.name)
    await loadSessions()
  } catch (error) {
    ElMessage.error(error instanceof Error ? error.message : '重命名会话失败')
  }
}

async function handlePin(payload: { id: string; pinned: boolean }): Promise<void> {
  try {
    await pinSession(payload.id, payload.pinned)
    await loadSessions()
    ElMessage.success(payload.pinned ? '已置顶' : '已取消置顶')
  } catch (error) {
    ElMessage.error(error instanceof Error ? error.message : '置顶操作失败')
  }
}

/** P7.5：导出当前会话为 Markdown 文件（前端 Blob 下载，不新增后端接口）。 */
async function handleExport(target: SessionSummary): Promise<void> {
  try {
    const [detail, timeline] = await Promise.all([
      getSession(target.id),
      fetchTimeline(target.id),
    ])
    const markdown = buildSessionMarkdown(detail.messages ?? [], {
      id: detail.id,
      name: detail.name ?? target.name,
      model: detail.model,
      timeline: timeline.items,
      turns: timeline.turns,
    })
    const blob = new Blob([markdown], { type: 'text/markdown;charset=utf-8' })
    const url = URL.createObjectURL(blob)
    const link = document.createElement('a')
    link.href = url
    link.download = markdownFileName(detail.name ?? target.name)
    document.body.appendChild(link)
    link.click()
    link.remove()
    URL.revokeObjectURL(url)
  } catch (error) {
    ElMessage.error(error instanceof Error ? error.message : '导出会话失败')
  }
}

async function handleDelete(target: SessionSummary): Promise<void> {
  try {
    await ElMessageBox.confirm(`确定删除会话「${target.name || target.id}」？`, '删除会话', {
      confirmButtonText: '删除',
      cancelButtonText: '取消',
      type: 'warning',
    })
  } catch {
    return
  }
  try {
    await deleteSession(target.id)
    if (activeId.value === target.id) {
      activeId.value = null
      sessionStorage.removeItem(ACTIVE_SESSION_KEY)
    }
    await loadSessions()
  } catch (error) {
    ElMessage.error(error instanceof Error ? error.message : '删除会话失败')
  }
}

/** 请求幂等键：同一动作的网络重试复用同一个 turn，不创建第二轮。 */
function newIdempotencyKey(): string {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    return crypto.randomUUID()
  }
  return `req-${Date.now()}-${Math.random().toString(36).slice(2)}`
}

async function handleSend(): Promise<void> {
  const raw = input.value.trim()
  const hasGeneralDraft = !activeId.value && Boolean(generalDraft.value)
  if (!activeId.value && draftEnvironment.value && !clusters.value.some(c => c.id === draftEnvironment.value)) return
  if ((!activeId.value && !hasGeneralDraft) || !raw || submitting.value || sending.value || recovering.value || stream.running.value) {
    return
  }
  if (diagnosticMemories.value && /^(?:请)?(?:帮我)?(?:记住|保留|保存)(?:刚才|这次|本轮)(?:的)?(?:排查方法|排查经验|诊断经验)[。！!]?$/u.test(raw)) {
    input.value = ''
    const turn = latestTurn.value
    if (memorySuggestion.value || !turn || turn.status !== 'done') {
      reviewMemorySuggestion()
      return
    }
    sending.value = true
    try {
      const env = await apiPost<DiagnosticMemoryDraft>('/me/memories/draft', {
        sourceSessionId: turn.session_id,
        sourceTurnId: turn.turn_id,
      })
      if (activeId.value !== turn.session_id) return
      diagnosticMemories.value?.reviewSuggestion(env.data ?? undefined)
      if (!env.data) ElMessage.info('本轮没有可自动提炼的经验，可手工填写。')
    } catch (error) {
      if (activeId.value === turn.session_id) {
        diagnosticMemories.value?.reviewSuggestion()
        ElMessage.warning(error instanceof Error ? error.message : '暂无法生成草稿，可手工填写。')
      }
    } finally {
      sending.value = false
    }
    return
  }
  const available = composerRef.value?.availableSkills ?? []
  const { cleaned, names } = extractSkillMentions(raw, available)
  submitting.value = true
  sending.value = true
  input.value = ''
  try {
    let sessionId = activeId.value
    let idempotencyKey = newIdempotencyKey()
    if (!sessionId) {
      // 通用首发：创建会话与首条消息共用一个 draftId。创建响应丢失时，
      // 重试会由服务端同键返回原会话，不会新建第二个空会话。
      const draft = generalDraft.value ?? { key: newIdempotencyKey() }
      generalDraft.value = draft
      persistGeneralDraft()
      idempotencyKey = draft.key
      if (!draft.sessionId) {
        const session = await createSession(draft.clusterId
          ? { mode: 'cluster', clusterId: draft.clusterId, idempotencyKey: draft.key }
          : { mode: 'general', idempotencyKey: draft.key })
        draft.sessionId = session.id
        persistGeneralDraft()
        activeId.value = session.id
        sessionStorage.setItem(ACTIVE_SESSION_KEY, session.id)
      }
      if (!draft.sessionId) throw new Error('会话创建未返回标识')
      sessionId = draft.sessionId
    } else if (generalDraft.value?.sessionId === sessionId) {
      // 已创建但首轮尚未确认受理：继续复用同一个 draftId。
      idempotencyKey = generalDraft.value.key
    }
    const result = await sendMessage(sessionId, {
      query: cleaned || raw,
      modelId: nextModel.value || undefined,
      skills: names,
      idempotencyKey,
    })
    if (generalDraft.value?.sessionId === sessionId) {
      // 首轮已受理（含 duplicate 重放）。后续消息由 activeId 走独立请求键。
      clearGeneralDraft()
    }
    if (result.duplicate) {
      void stream.resync()
    }
    await loadSessions()
  } catch (error) {
    sending.value = false
    if (!input.value) input.value = raw
    if (nextModel.value) void refreshModels()
    ElMessage.error(error instanceof Error ? error.message : '发送失败')
  } finally {
    submitting.value = false
  }
}

/** 结构化回答回传（问题卡）；选择只表达业务决策，不授予写权限。 */
function handleAnswer(payload: {
  interactionId: string
  status: 'selected' | 'text' | 'skipped'
  optionId?: string
  text?: string
}): void {
  const turnId = stream.pending.value?.turn_id ?? ''
  if (!activeId.value || !turnId || recovering.value) {
    return
  }
  void answerInteraction(activeId.value, {
    interactionId: payload.interactionId,
    turnId,
    status: payload.status,
    optionId: payload.optionId,
    text: payload.text,
  }).catch((error) => {
    ElMessage.error(error instanceof Error ? error.message : '提交回答失败')
  })
}

/** 停止当前正在执行的会话运行。 */
function handleStop(): void {
  const id = activeId.value
  if (!id || stoppingSession.value === id) {
    return
  }
  stoppingSession.value = id
  void cancelRun(id, AbortSignal.timeout(10_000)).catch((error) => {
    if (stoppingSession.value !== id) return
    stoppingSession.value = ''
    if (activeId.value !== id) return
    void stream.resync()
    ElMessage.warning(error instanceof Error && error.name !== 'TimeoutError'
      ? error.message
      : '暂未确认停止，正在同步会话')
  })
}

watch([stoppingSession, activeId], ([id, active], _, onCleanup) => {
  if (!id || id !== active) return
  // 终态事件丢失时重取快照。仅在服务端确认终态后恢复发送。
  const syncTimer = window.setTimeout(() => void stream.resync(), 5_000)
  const settleTimer = window.setTimeout(() => {
    stoppingSession.value = ''
    ElMessage.warning('暂未确认停止，可重试停止或重新同步会话')
  }, 15_000)
  onCleanup(() => {
    window.clearTimeout(syncTimer)
    window.clearTimeout(settleTimer)
  })
})

/**
 * §12.3 等待确认入口：滚动定位到当前请求的确认卡并短暂高亮。
 * 锚点用 turn_id + interaction_id（与 TurnBlock 的 itemAnchor 同源），不用数组下标。
 */
let locateTimer: number | undefined
let locateTarget: HTMLElement | null = null
function clearLocateFlash(): void {
  window.clearTimeout(locateTimer)
  locateTarget?.classList.remove('locate-flash')
  locateTarget = null
}
function locateInteraction(interactionId: string): void {
  const turnId = stream.pending.value?.turn_id ?? latestTurn.value?.turn_id
  if (!turnId || !interactionId) return
  const target = document.getElementById(`step-${turnId}-${interactionId}`)
  if (!target) {
    ElMessage.warning('未找到对应的确认卡，请在该轮消息中查看')
    return
  }
  clearLocateFlash()
  const reduced = window.matchMedia?.('(prefers-reduced-motion: reduce)').matches
  target.scrollIntoView({ behavior: reduced ? 'instant' : 'smooth', block: 'center' })
  // 重复点击时重启动画：先移除类并强制重排，再加回。
  void target.offsetWidth
  target.classList.add('locate-flash')
  locateTarget = target
  locateTimer = window.setTimeout(clearLocateFlash, 1600)
}
onUnmounted(clearLocateFlash)

/** 审批回传：把用户选择回传给服务端。 */
function handleApprove(value: string,id?:string): void {
  if (!activeId.value || recovering.value) {
    return
  }
  void approveRun(activeId.value, value,id, stream.pending.value?.revision).catch((error) => {
    ElMessage.error(error instanceof Error ? error.message : '审批回传失败')
  })
}

/** 审批拒绝：与旧 UI 一致，回传 `no` 作为否定选择。 */
function handleReject(id?:string): void {
  if (!activeId.value || recovering.value) {
    return
  }
  void approveRun(activeId.value, 'no',id, stream.pending.value?.revision).catch((error) => {
    ElMessage.error(error instanceof Error ? error.message : '拒绝回传失败')
  })
}

/**
 * P12.4 集群工作台入口：`/app/chat?cluster=<id>&new=1` 表示“为这个目标新建
 * 一个会话”。这里只设置新会话目标并调用新建，不改写任何已有会话的绑定；
 * 目标不可用时给出明确提示，不回落其它集群。
 */
/**
 * P4.7 审计中心 / 报告页的会话入口：`/app/chat?session=<id>` 表示直接打开
 * 该会话。这里只负责切换；能不能看得见仍由后端按 owner / admin 判定
 * （越权与不存在同形 404，页面收到错误就诚实提示，不回落其它会话）。
 */
async function retryHistory(): Promise<void> {
  await loadSessions()
  if (!historyFailed.value) {
    await applySessionEntry()
    await restoreGeneralDraftState()
  }
}

async function applySessionEntry(): Promise<void> {
  if (!route) {
    return
  }
  const id = route.query.session
  if (typeof id !== 'string' || !id) {
    return
  }
  const query = { ...route.query }
  delete query.session
  await router.replace({ query })
  if (!sessions.value.some((session) => session.id === id)) {
    ElMessage.warning('该会话不存在或你无权查看')
    return
  }
  selectSession(id)
  sessionStorage.setItem(ACTIVE_SESSION_KEY, id)
}

async function applyClusterEntry(): Promise<void> {
  if (!route) {
    return
  }
  const id = route.query.cluster
  if (typeof id !== 'string' || !id) {
    if (route.query.new === '1') {
      const query = { ...route.query }
      delete query.new
      await router.replace({ query })
      startDraft()
    }
    return
  }
  const createNew = route.query.new === '1'
  if (createNew) {
    const query = { ...route.query }
    delete query.new
    delete query.cluster
    await router.replace({ query })
  }
  const available = clusters.value.find((cluster) => cluster.id === id)
  if (!available) {
    ElMessage.warning('该集群未接入或你无权访问；未创建会话（不会自动改用其它集群）')
    return
  }
  if (createNew) {
    localStorage.setItem(lastEnvironmentKey(), id)
    startDraft(id)
  }
}

async function restoreGeneralDraftState(): Promise<void> {
  const draft = generalDraft.value
  if (activeId.value) {
    if (sessions.value.some((session) => session.id === activeId.value)) {
      if (draft?.sessionId === activeId.value) clearGeneralDraft()
      return
    }
    if (draft?.sessionId === activeId.value) {
      // 待首发草稿被历史列表隐藏是预期行为；用只读时间线确认它仍存在，
      // 已删除/过期的草稿不能凭本地记录复活。
      try {
        await fetchTimeline(activeId.value)
        return
      } catch {
        clearGeneralDraft()
      }
    }
    activeId.value = null
    sessionStorage.removeItem(ACTIVE_SESSION_KEY)
  }
  if (!generalDraft.value || (generalDraft.value.sessionId && !sessions.value.some((s) => s.id === generalDraft.value?.sessionId))) {
    // 落页即一个新草稿：只存在本地，首次发送才创建服务端会话。
    handleCreate()
  }
}

onMounted(async () => {
  void refreshModels()
  await Promise.all([loadSessions(), loadScope()])
  if (!historyFailed.value) await applySessionEntry()
  await applyClusterEntry()
  if (!historyFailed.value) await restoreGeneralDraftState()
  if (!activeId.value && !generalDraft.value) handleCreate()
  if (!scopeFailed.value && !activeId.value && draftEnvironment.value &&
    !clusters.value.some(cluster => cluster.id === draftEnvironment.value)) startDraft()
})

// 会话切换：先由 connect 内部 clear() 中止旧连接，再订阅新会话。
// immediate 不可省：activeId 从 sessionStorage 恢复时首帧不会触发 watch，
// 缺了它刷新后不会订阅 SSE（页面停在「未连接 / 暂无消息」）。
watch(
  activeId,
  (id) => {
    stoppingSession.value = ''
    branchOrigin.value = null
    clearLocateFlash()
    if (id) {
      void getBranchOrigin(id).then(origin => {
        if (activeId.value === id && origin?.sessionId && origin.turnId) branchOrigin.value = origin
      }).catch(() => undefined)
      if (generalDraft.value?.sessionId !== id) sending.value = false
      void stream.connect(id)
    } else {
      stream.stop()
      sending.value = false
    }
  },
  { immediate: true },
)

// 运行状态只由规范 Turn 状态驱动：出现终态即复位发送态并刷新列表。
watch(
  () => stream.running.value,
  (running) => {
    if (!running && stoppingSession.value === activeId.value) stoppingSession.value = ''
    if (!running && sending.value) {
      sending.value = false
      void loadSessions()
    }
  },
)

// protocol 升级（426）或 fatal：提示用户手动重新同步，不静默重试。
watch(
  () => stream.state.value.fatal,
  (fatal) => {
    if (fatal) {
      sending.value = false
      ElMessage.error(fatal.message || '输出未能可靠保存，请重新同步')
    }
  },
)
</script>

<template>
  <section class="chat-page" :class="{ 'ctx-collapsed': conversationsCollapsed, 'draft-page': !activeId }" @keydown.esc="mobileDrawerOpen = false">
    <el-dialog v-model="showClusterPicker" title="选择工作环境" width="min(420px, 92vw)" append-to-body>
      <p v-if="scopeFailed" role="status">工作环境加载失败。 <el-button text @click="loadScope">重试</el-button></p>
      <el-input v-model="clusterQuery" placeholder="搜索集群" clearable aria-label="搜索集群" />
      <div class="cluster-dialog-list">
        <button class="cluster-dialog-option" type="button" @click="chooseEnvironment()">
          通用对话 <span>无需集群授权，直接输入 ›</span>
        </button>
        <button v-for="cluster in matchingClusters" :key="cluster.id" class="cluster-dialog-option" type="button" @click="chooseEnvironment(cluster.id)">
          {{ cluster.name }} <span>开始集群对话 ›</span>
        </button>
        <p v-if="!scopeFailed && !matchingClusters.length">没有匹配的集群，仍可使用通用对话</p>
        <el-button text @click="router.push('/app/permissions?apply=1')">申请其他环境的权限</el-button>
      </div>
    </el-dialog>
    <el-dialog v-model="showEnvironmentChange" :title="`将在「${changingEnvironmentName}」新建会话`"
      width="min(520px, 92vw)" append-to-body @closed="summaryInput = ''; summaryPreview = ''; summaryError = ''">
      <p>新会话从空白开始，你可以在发送前编辑需求。</p>
      <template v-if="environmentChange?.canPreview">
        <label for="environment-summary">需求摘要</label>
        <el-input id="environment-summary" v-model="summaryInput" maxlength="500" :disabled="summaryBusy"
          placeholder="手写一行需求，请省略资源名、日志和凭据" @input="summaryPreview = ''" />
        <el-button text :disabled="!summaryInput.trim() || summaryBusy || recovering" @click="previewEnvironmentSummary(false)">
          预览需求摘要
        </el-button>
        <p v-if="summaryPreview" class="environment-preview" role="status">{{ summaryPreview }}</p>
        <p v-if="summaryError" role="alert">{{ summaryError }}</p>
      </template>
      <template #footer>
        <el-button @click="showEnvironmentChange = false">取消</el-button>
        <el-button :disabled="summaryBusy" @click="openEnvironmentDraft(environmentChange?.clusterId)">
          {{ activeSession?.clusterId ? '手写需求' : '空白开始' }}
        </el-button>
        <el-button v-if="summaryPreview" type="primary" :disabled="summaryBusy || recovering"
          @click="previewEnvironmentSummary(true)">确认并填入草稿</el-button>
      </template>
    </el-dialog>
    <ConversationList
      id="chat-history-drawer"
      :role="mobileDrawerOpen ? 'dialog' : undefined"
      :aria-modal="mobileDrawerOpen ? true : undefined"
      aria-label="会话列表"
      @keydown.tab="keepDrawerFocus"
      class="chat-side"
      :class="{ 'drawer-open': mobileDrawerOpen }"
      :sessions="sessions"
      :active-id="activeId"
      :cluster-names="clusterLabels"
      :current-user-id="auth.user?.userId"
      :loading="loading"
      :failed="historyFailed"
      :collapsed="conversationsCollapsed"
      @create="handleCreate"
      @select="selectSession"
      @delete="handleDelete"
      @rename="handleRename"
      @pin="handlePin"
      @export="handleExport"
      @refresh="retryHistory"
      @toggle="conversationsCollapsed = !conversationsCollapsed"
    />
    <div
      v-if="mobileDrawerOpen"
      class="mobile-backdrop"
      aria-hidden="true"
      @click="mobileDrawerOpen = false"
    />
    <main class="chat-main">
      <header class="chat-head">
        <el-button
          class="mobile-menu-btn"
          circle
          plain
          size="small"
          :icon="ChatDotRound"
          aria-label="打开会话列表"
          aria-controls="chat-history-drawer"
          :aria-expanded="mobileDrawerOpen"
          @click="openMobileHistory"
        />
        <div class="chat-heading">
          <h2>{{ activeSession?.name || (activeId ? '会话' : 'AI 助手') }}</h2>

        </div>
        <div v-if="activeSession" class="chat-meta">
          <DiagnosticMemories v-if="!viewingOthersSession && activeSession.mode !== 'general'" ref="diagnosticMemories" :cluster-id="activeSession.clusterId" :clusters="clusters"
            :referenced-ids="contextBudget?.memory_ids" :session-id="activeSession.id"
            :turn-id="latestTurn?.turn_id" @source="openMemorySource" />
          <el-button v-if="branchOrigin" text size="small" @click="openBranchSource">继承历史问答 · 查看来源</el-button>
          <span class="cluster-badge" :title="activeSession.clusterId || ''">
            {{ activeSession.mode === 'general' ? '模式：通用对话' : `目标集群：${activeClusterName || '未绑定'}` }}
          </span>
          <span class="owner-badge" :title="activeOwnerName">
            创建者：{{ activeOwnerName || '未知' }}
          </span>
          <span v-if="viewingOthersSession" class="state-pill tone-waiting" title="管理员查看他人会话，操作仍按平台权限与目标授权判定">
            他人会话
          </span>
          <span class="state-pill" :class="`tone-${sessionStateTone(activeSession.state)}`">
            {{ activeSession.state }}
          </span>
        </div>
      </header>
      <div v-if="activeId" class="chat-body">
        <template v-if="activeSession">
          <main class="chat-stream">
            <header class="stream-bar">
              <div class="stream-state">
                <span class="state-pill" role="status" :class="`tone-${streamTone(stream.status.value)}`">
                  {{ statusText }}
                </span>
                <span v-if="stream.lastFrameAt.value" class="stream-last">
                  最后事件更新于 {{ new Date(stream.lastFrameAt.value).toLocaleTimeString() }}
                </span>
              </div>
              <div class="stream-actions">
                <el-button size="small" text :icon="RefreshRight" @click="handleReconnect">
                  重连
                </el-button>
              </div>
            </header>
            <p v-if="stream.error.value && !stream.state.value.fatal" class="stream-error">{{ stream.error.value }}</p>
            <div v-if="stream.state.value.fatal" class="stream-error" role="alert">
              <span>{{ stream.state.value.fatal.message || '输出未能可靠保存，请重新同步' }}</span>
              <el-button size="small" text type="danger" @click="stream.resync()">重新同步</el-button>
            </div>
            <section v-if="showScopeWelcome && scopeWelcome" class="scope-welcome" aria-label="当前授权范围">
              <div class="scope-welcome-icon">AUTH</div>
              <div class="scope-welcome-copy">
                <strong>{{ scopeWelcome.title }}</strong>
                <p>{{ scopeWelcome.hint }}</p>
                <div v-if="scopeWelcome.tags.length" class="scope-tags">
                  <span v-for="tag in scopeWelcome.tags" :key="tag" class="scope-tag">{{ tag }}</span>
                </div>
              </div>
            </section>
            <p v-if="submitting && !stream.running.value" role="status">正在发送…</p>
            <MessageTimeline
              :turns="stream.turns.value"
              :question-index="stream.questions.value"
              :can-branch="!viewingOthersSession && !sending && !stream.running.value && !branching"
              @branch="handleBranch"
              :items="stream.items.value"
              :can-decide="canDecide && !recovering"
              :cluster-name="activeClusterName"
              empty-title="该会话暂无消息"
              empty-hint="在下方输入框描述你的运维问题；Agent 会先检查现场，再给出可复核的结论"
              @approve="handleApprove"
              @reject="handleReject"
              @answer="handleAnswer"
            />
            <el-button
              v-if="!viewingOthersSession && !stream.running.value && memorySuggestion &&
                reviewedMemoryTurn !== latestTurn?.turn_id"
              text size="small" @click="reviewMemorySuggestion"
            >
              保留这条排查经验
            </el-button>
          </main>
        </template>
        <p v-else role="status">
          {{ loading ? '正在加载会话…' : '会话暂不可用' }}
          <el-button v-if="!loading" text @click="retryHistory">重试</el-button>
        </p>
      </div>

      <footer class="chat-composer">
        <section v-if="!activeId" class="chat-welcome">
          <h1>你好，我是 AegisOps</h1>
          <p>你的云原生 AI 助手</p>
        </section>
        <ComposerBox
          ref="composerRef"
          v-model="input"
          :model="nextModel || activeSession?.model || ''"
          :models="modelOptions"
          :model-labels="modelLabels"
          @select-model="selectedModel = $event"
          :disabled="activeId ? (!activeSession || (!sending && recovering)) : !generalDraft || Boolean(draftEnvironment && !clusters.some(c => c.id === draftEnvironment))"
          :general="!activeId ? !draftEnvironment : activeSession?.mode === 'general'"
          :sending="sending || stream.running.value"
          :stopping="stoppingSession === activeId"
          :can-use-skills="canUseSkills && Boolean(activeSession?.clusterId || (!activeId && draftEnvironment))"
          @send="handleSend"
          @stop="handleStop"
        >
          <template #environment>
            <el-button text class="environment-button" :title="environmentName" aria-label="选择工作环境"
              :disabled="submitting" @click="clusterQuery = ''; showClusterPicker = true">
              {{ environmentName }} ▾
            </el-button>
          </template>
        </ComposerBox>
        <template v-if="!activeId">
          <div class="chat-shortcuts">
            <el-button v-for="[label, prompt] in shortcuts" :key="label" @click="prefill(prompt)">{{ label }}</el-button>
          </div>
          <p v-if="!draftEnvironment" class="draft-hint">通用对话未连接集群，可以咨询、编写配置或分析你提供的材料。<el-button text @click="router.push('/app/permissions?apply=1')">申请权限</el-button></p>
          <p v-if="scopeFailed" class="draft-hint" role="status">工作环境加载失败。 <el-button text @click="loadScope">重试</el-button></p>
        </template>
        <div v-if="activeSession" class="chat-budget">
          <!-- §12.3：任务栏自行判断按需展示（无计划/终态/空闲收起），常挂载以免丢失停止与定位入口 -->
          <TaskStatusBar
            :key="latestTurn?.turn_id"
            :turn="latestTurn"
            :pending="stream.pending.value"
            :stopping="stoppingSession === activeId"
            @stop="handleStop"
            @locate="locateInteraction"
          />
          <TokenUsageBadge :token="sessionToken" />
          <el-popover
            placement="top-end"
            trigger="click"
            :width="300"
            :show-arrow="false"
            popper-class="chat-budget-popper"
          >
            <template #reference>
              <button type="button" class="chat-budget-button" aria-label="上下文使用量">
                <span class="chat-budget-ring" aria-hidden="true"
                  :style="{ '--budget': `${Math.min(100, contextPercent ?? 0)}%` }" />
                {{ stream.running.value ? '上下文预算' : '上下文预算（上次请求）' }} ·
                {{ contextPercent === null ? '—' : `约 ${formatUsagePercent(contextPercent)}` }}
              </button>
            </template>
            <ContextUsagePanel :budget="contextBudget" :running="stream.running.value" />
          </el-popover>
        </div>
      </footer>
    </main>
  </section>
</template>

<style scoped>
.chat-budget {
  position: relative;
  display: flex;
  flex-wrap: wrap;
  justify-content: center;
  align-items: center;
  gap: 4px 10px;
  padding-top: 4px;
}
.chat-budget-button {
  display: inline-flex;
  gap: 6px;
  align-items: center;
  background: transparent;
  border: 0;
  color: var(--app-muted);
  font-size: 12px;
  cursor: pointer;
}
.chat-budget-button:hover {
  color: var(--app-text);
}
.chat-budget-ring {
  width: 14px;
  height: 14px;
  border-radius: 50%;
  background: conic-gradient(currentColor var(--budget), var(--app-border) 0);
  mask: radial-gradient(transparent 48%, black 53%);
}
.cluster-dialog-list { display: flex; flex-direction: column; gap: 8px; max-height: 320px; overflow-y: auto; margin-top: 14px; }
.cluster-dialog-option { display: flex; justify-content: space-between; gap: 12px; width: 100%; padding: 12px; border: 1px solid var(--app-hairline); border-radius: 8px; color: var(--app-text); background: var(--app-card-bg); cursor: pointer; text-align: left; }
.cluster-dialog-option:hover { border-color: var(--app-accent); }
.cluster-dialog-option span { color: var(--app-accent); white-space: nowrap; }
.chat-page {
  display: grid;
  /* 对齐原型 .chat-pane：会话栏 240px + 16px 间距；收起态 56px */
  grid-template-columns: 240px minmax(0, 1fr);
  /* 行必须显式填满容器，否则隐式 auto 行按内容高度撑开，把输入框顶出视口 */
  grid-template-rows: minmax(0, 1fr);
  gap: 16px;
  /* P7.2 经典双栏：由 .app-main（flex 列）约束为"占满可用高度"，消息再多也不把输入框顶下去 */
  flex: 1 1 0;
  min-height: 0;
  overflow: hidden;
  transition: grid-template-columns 0.2s ease;
}

.chat-page.ctx-collapsed {
  grid-template-columns: 56px minmax(0, 1fr);
}

.chat-main {
  display: flex;
  flex-direction: column;
  min-width: 0;
  min-height: 0;
}

.chat-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  padding: 0 4px 10px;
}

.chat-heading {
  display: flex;
  align-items: center;
  gap: 10px;
  min-width: 0;
}

.chat-heading h2 {
  margin: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  font-size: 15px;
  font-weight: 600;
}

.chat-id {
  max-width: 160px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  padding: 0 8px;
  border: 1px solid var(--app-hairline);
  border-radius: 6px;
  background: var(--app-neutral-soft);
  color: var(--app-muted);
  font-family: 'JetBrains Mono', Consolas, monospace;
  font-size: 11px;
  line-height: 18px;
}

.chat-meta {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 6px 10px;
  flex: none;
}

.chat-count {
  font-size: 12px;
  color: var(--app-muted);
}

.target-picker {
  display: flex;
  align-items: center;
  gap: 8px;
  flex: none;
}

.target-label {
  font-size: 11.5px;
  color: var(--app-muted);
  white-space: nowrap;
}

/* 当前会话绑定目标：与“新会话目标”选择器视觉分离，避免误以为切换器会迁移会话。 */
.cluster-badge,
.owner-badge {
  max-width: 220px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  padding: 2px 9px;
  border-radius: 999px;
  font-size: 11.5px;
  font-weight: 600;
}

.cluster-badge {
  border: 1px solid var(--app-accent-border);
  background: var(--app-accent-soft);
  color: var(--app-accent-2);
}

.owner-badge {
  max-width: 150px;
  border: 1px solid var(--app-border);
  background: var(--app-surface-2);
  color: var(--app-muted);
}

.chat-body {
  display: flex;
  flex: 1;
  flex-direction: column;
  min-height: 0;
  overflow: hidden;
  /* P7.6 海拔：画布比侧栏/会话列表亮一档 + 微弱内发光，解决"中间一大块黑" */
  background: var(--app-canvas);
  box-shadow: var(--app-canvas-inset);
  border: 1px solid var(--app-hairline);
  border-radius: var(--app-radius);
}

.chat-stream {
  display: flex;
  flex: 1;
  flex-direction: column;
  min-height: 0;
  overflow: hidden;
}

.stream-bar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  padding: 0 2px 8px;
}

.stream-state {
  display: flex;
  align-items: center;
  gap: 10px;
  min-width: 0;
}

.stream-state .state-pill {
  font-variant: tabular-nums;
}

.stream-last {
  font-size: 12px;
  color: var(--app-faint);
}

.stream-actions {
  flex: none;
}

/* P7.6 断流提示：软色玻璃条 + 左侧高亮条 + 微弱光晕，替代原来的纯色块 */
.stream-error {
  display: flex;
  align-items: center;
  margin: 0 0 8px;
  padding: 7px 12px;
  border: 1px solid var(--app-danger-border);
  border-left: 2px solid var(--app-danger);
  border-radius: var(--app-radius-sm);
  background: var(--app-danger-soft);
  box-shadow: 0 0 18px -8px var(--app-danger);
  color: var(--app-danger);
  font-size: 12px;
}

.scope-welcome {
  display: flex;
  align-items: flex-start;
  gap: 12px;
  flex: none;
  margin: 4px 0 12px;
  padding: 14px 16px;
  border: 1px solid var(--app-accent-border);
  border-radius: var(--app-radius);
  background:
    linear-gradient(135deg, rgba(99, 102, 241, 0.1), transparent 62%),
    var(--app-surface-2);
  box-shadow: 0 0 28px -18px var(--app-accent);
}

.scope-welcome-icon {
  flex: none;
  padding: 4px 7px;
  border: 1px solid var(--app-accent-border);
  border-radius: 6px;
  color: var(--app-accent-2);
  font-family: var(--app-font-mono, monospace);
  font-size: 10px;
  font-weight: 700;
  letter-spacing: 0.08em;
}

.scope-welcome-copy {
  min-width: 0;
}

.scope-welcome-copy strong {
  display: block;
  margin-bottom: 5px;
  color: var(--app-strong);
  font-size: 13px;
}

.scope-welcome-copy p {
  margin: 0;
  color: var(--app-muted);
  font-size: 12px;
  line-height: 1.7;
}

.scope-tags {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
  margin-top: 9px;
}

.scope-tag {
  padding: 2px 8px;
  border: 1px solid rgba(34, 211, 238, 0.26);
  border-radius: 999px;
  background: rgba(34, 211, 238, 0.08);
  color: var(--app-accent-2);
  font-family: var(--app-font-mono, monospace);
  font-size: 11px;
}

.chat-composer {
  display: flex;
  flex-direction: column;
  gap: 8px;
  padding-top: 12px;
}

/* P7.5：移动端（≤768px）会话列表改为抽屉，默认收起、顶栏按钮唤出。 */
.mobile-menu-btn {
  display: none;
  flex: none;
}

.mobile-backdrop {
  display: none;
}

@media (max-width: 1023px) {
  .chat-page,
  .chat-page.ctx-collapsed {
    grid-template-columns: minmax(0, 1fr);
  }

  .mobile-menu-btn {
    display: inline-flex;
  }

  .chat-side {
    position: fixed;
    top: 8px;
    bottom: 8px;
    left: 8px;
    width: 300px;
    max-width: 86vw;
    z-index: 50;
    visibility: hidden;
    transform: translateX(-110%);
    transition: transform 0.22s ease;
  }

  .chat-side.drawer-open {
    visibility: visible;
    transform: translateX(0);
  }

  .mobile-backdrop {
    display: block;
    position: fixed;
    inset: 0;
    z-index: 40;
    background: rgba(0, 0, 0, 0.45);
    backdrop-filter: blur(2px);
  }
}

.chat-main {
  background: radial-gradient(ellipse 540px 380px at 50% 30%, var(--app-chat-glow-active), transparent), var(--app-chat-base);
}
.draft-page .chat-main {
  overflow-y: auto;
  background: radial-gradient(ellipse min(540px, 80vw) 380px at 50% 30%, var(--app-chat-glow), transparent), var(--app-chat-base);
}
.chat-head, .chat-side { background: var(--app-chat-nav); }
.chat-body {
  background: transparent;
  box-shadow: none;
}
.chat-composer {
  width: min(100%, 900px);
  margin-inline: auto;
}
.draft-page .chat-composer {
  width: min(100%, 760px);
  margin-block: auto;
  padding: 24px 12px;
  box-sizing: border-box;
}
.chat-welcome { text-align: center; margin-bottom: 16px; }
.chat-welcome h1 { font-size: 28px; margin: 0 0 8px; }
.chat-welcome p { font-size: 16px; margin: 0; }
.chat-shortcuts { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 8px; margin-top: 8px; }
.chat-shortcuts .el-button { margin: 0; }
.chat-page :is(button, [role="button"]):focus-visible { outline: 2px solid var(--app-accent); outline-offset: 2px; }
.draft-hint { font-size: 14px; text-align: center; margin: 8px 0 0; }
.environment-button { max-width: min(220px, 35vw); }
.environment-button :deep(span) { display: block; overflow: hidden; text-overflow: ellipsis; }
@media (max-width: 639px) {
  .chat-shortcuts { grid-template-columns: minmax(0, 1fr); }
}
.environment-preview { overflow-wrap: anywhere; white-space: pre-wrap; }
.cluster-dialog-option { overflow-wrap: anywhere; }
@media (prefers-reduced-motion: reduce) {
  .chat-side { transition: none; }
}
</style>
