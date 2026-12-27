<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import { Refresh } from '@element-plus/icons-vue'
import { useAuthStore } from '@/stores/auth'
import { ApiRequestError } from '@/api/request'
import { randomUuid } from '@/utils/uuid'
import { listClusters } from '@/api/clusters'
import type { Cluster } from '@/api/types'
import {
  capabilityLabels,
  decideRequest,
  durationLabel,
  isRequestOpen,
  requestActions,
  requestCapabilities,
  requestStatus,
  reviewHistory,
  reviewQueue,
  reviewRequest,
  type AdminAccessRequest,
  type Capability,
  type IdentitySnapshot,
  type RequestDecision,
} from '@/api/access'

const router = useRouter()
const auth = useAuthStore()
const sourceLabels: Record<string, string> = {
  local: '本地',
  oidc: '企业SSO',
  portal: '效能平台',
  'local+oidc': '本地+SSO',
}
function sourceLabel(source?: string) {
  const key = source || 'local'
  return sourceLabels[key] ?? key
}
function accountLabel(identity?: IdentitySnapshot) {
  if (!identity) return ''
  return identity.displayName
    ? `${identity.username}（${identity.displayName}）`
    : identity.username
}
function applicantText(row: AdminAccessRequest) {
  if (row.request.applicant) return accountLabel(row.request.applicant)
  if (row.currentApplicant) return `当前账号：${accountLabel(row.currentApplicant)}`
  return `身份信息缺失（${row.applicantId}）`
}
const applicantIdentity = computed(
  () => selected.value?.request.applicant || selected.value?.currentApplicant,
)
const requestsEnabled = ref(true)
const rows = ref<AdminAccessRequest[]>([])
const view = ref<'queue' | 'all'>('queue')
const filters = reactive({ q: '', status: '' })
const dateRange = ref<[string, string] | null>(null)
const offset = ref(0)
const loading = ref(false)
const saving = ref(false)
const error = ref('')
const selected = ref<AdminAccessRequest | null>(null)
const clusters = ref<Cluster[]>([])
const disclose = ref(false)
const eventLabels: Record<string, string> = {
  submitted: '提交申请',
  supplement: '补充或修改',
  confirm: '确认目标',
  withdraw: '撤回申请',
  resolve: '定位目标',
  request_info: '要求补充',
  approve: '批准',
  reject: '拒绝',
}
const grantStateLabels: Record<string, string> = {
  none: '未批准',
  active: '生效中',
  partial: '部分动作仍有效',
  inactive: '已失效或已撤销',
  unverifiable: '待核实（目标或依据当前无法核实）',
}
function time(value?: string | null) {
  return value ? new Date(value).toLocaleString('zh-CN') : '—'
}
function statusClass(status: string) {
  if (status === 'approved') return 'ok'
  if (status === 'rejected' || status === 'withdrawn') return 'danger'
  if (status === 'needs_info') return 'muted'
  return 'warn'
}
const grantState = computed(() => selected.value?.grantState || 'unverifiable')
const grantStateClass = computed(() => {
  if (grantState.value === 'active') return 'ok'
  if (grantState.value === 'inactive') return 'danger'
  if (grantState.value === 'partial') return 'warn'
  return 'muted'
})
const form = reactive({
  action: 'approve' as RequestDecision['action'],
  clusterId: '',
  publicName: '',
  namespace: '',
  capabilities: [] as Capability[],
  durationDays: 7,
  longTerm: false,
  note: '',
})
const pending = ref<{ key: string; id: string; body: RequestDecision } | null>(null)
const approvableCapabilities = computed(() =>
  (['diagnose', 'operate'] as Capability[]).filter((c) =>
    requestActions([c]).every((a) => selected.value?.request.actions.includes(a)),
  ),
)
let searchGeneration = 0
let searchTimer: ReturnType<typeof setTimeout> | undefined
async function load() {
  const generation = ++searchGeneration
  loading.value = true
  error.value = ''
  try {
    const result =
      view.value === 'queue'
        ? await reviewQueue(offset.value)
        : await reviewHistory({
            q: filters.q.trim(),
            status: filters.status,
            from: dateRange.value
              ? new Date(`${dateRange.value[0]}T00:00:00`).toISOString()
              : undefined,
            to: dateRange.value
              ? new Date(`${dateRange.value[1]}T23:59:59.999`).toISOString()
              : undefined,
            offset: offset.value,
          })
    if (generation === searchGeneration) rows.value = result
  } catch (e) {
    if (generation === searchGeneration)
      error.value = e instanceof Error ? e.message : '申请列表加载失败'
  } finally {
    if (generation === searchGeneration) loading.value = false
  }
}
function changePage(delta: number) {
  offset.value = Math.max(0, offset.value + delta)
  void load()
}
function applyFilters() {
  offset.value = 0
  void load()
}
watch(view, applyFilters)
watch(
  () => [filters.q, filters.status, dateRange.value],
  () => {
    if (searchTimer !== undefined) clearTimeout(searchTimer)
    searchTimer = setTimeout(applyFilters, 300)
  },
)
onBeforeUnmount(() => {
  if (searchTimer !== undefined) clearTimeout(searchTimer)
  ++searchGeneration
})
function openUserPermissions() {
  const username = applicantIdentity.value?.username
  if (username) void router.push({ path: '/app/users', query: { q: username } })
}
async function open(id: string) {
  error.value = ''
  try {
    selected.value = await reviewRequest(id)
    const r = selected.value.request
    const requestedLongTerm = Boolean(r.input.longTerm)
    Object.assign(form, {
      action:
        r.status === 'pending_review'
          ? 'approve'
          : auth.role === 'admin'
            ? 'resolve'
            : 'request_info',
      clusterId: selected.value.clusterId,
      publicName: r.target?.name || '',
      namespace: r.target?.namespace || r.input.namespace,
      capabilities: [...r.input.capabilities],
      longTerm: requestedLongTerm && Boolean(selected.value.canApproveLongTerm),
      durationDays: Math.min(
        requestedLongTerm
          ? (selected.value.maxDurationDays ?? 30)
          : r.input.durationDays,
        selected.value.maxDurationDays ?? r.input.durationDays,
      ),
      note: '',
    })
    disclose.value = false
    if (auth.role === 'admin') clusters.value = await listClusters()
  } catch (e) {
    error.value = e instanceof Error ? e.message : '详情加载失败'
  }
}
async function decide() {
  if (!selected.value || saving.value) return
  if (!pending.value) {
    if (!form.note.trim()) {
      error.value = '请填写可向申请人公开的处理说明'
      return
    }
    if (form.action === 'resolve' && !disclose.value) {
      error.value = '请确认目标名称和 Namespace 可以向申请人公开'
      return
    }
    const body: RequestDecision = {
      action: form.action,
      expectedVersion: selected.value.request.version,
      note: form.note,
    }
    if (form.action === 'resolve')
      Object.assign(body, {
        clusterId: form.clusterId,
        publicName: form.publicName,
        namespace: form.namespace,
      })
    if (form.action === 'approve')
      Object.assign(
        body,
        form.longTerm
          ? { capabilities: [...form.capabilities], longTerm: true }
          : { capabilities: [...form.capabilities], durationDays: form.durationDays },
      )
    pending.value = { id: selected.value.request.id, key: randomUuid(), body }
  }
  saving.value = true
  error.value = ''
  try {
    selected.value = await decideRequest(pending.value.id, pending.value.key, pending.value.body)
    pending.value = null
    await load()
  } catch (e) {
    const message = e instanceof Error ? e.message : '处理结果尚未确认，请重试原决定'
    if (e instanceof ApiRequestError && [400, 403, 404, 409].includes(e.status))
      pending.value = null
    if (e instanceof ApiRequestError && e.status === 409 && selected.value) { await open(selected.value.request.id); await load() }
    if (e instanceof ApiRequestError && [403, 404].includes(e.status)) selected.value = null
    error.value = message
  } finally {
    saving.value = false
  }
}
onMounted(async () => {
  try {
    requestsEnabled.value = (await requestCapabilities()).requestsEnabled !== false
  } catch {
    requestsEnabled.value = false
  }
  await load()
})
</script>

<template>
  <main class="review-page">
    <header>
      <div>
        <h1>权限申请处理</h1>
        <p>仅展示当前有资格处理的申请，禁止本人自审。申请信息不提供聊天历史访问资格。</p>
      </div>
    </header>
    <div class="view-bar">
      <el-radio-group v-model="view">
        <el-radio-button value="queue">待我审批</el-radio-button>
        <el-radio-button value="all">全部申请</el-radio-button>
      </el-radio-group>
      <el-button size="small" :icon="Refresh" :disabled="!!pending" @click="load"
        >刷新</el-button
      >
    </div>
    <div v-if="view === 'all'" class="history-filters">
      <el-input
        v-model="filters.q"
        clearable
        maxlength="100"
        placeholder="搜索用户名、显示名、集群或 Namespace"
        aria-label="搜索用户名、显示名、集群或 Namespace"
        @keyup.enter="applyFilters"
      />
      <el-select v-model="filters.status" clearable placeholder="全部状态" aria-label="按状态筛选">
        <el-option
          v-for="(label, value) in requestStatus"
          :key="value"
          :value="value"
          :label="label"
        />
      </el-select>
      <el-date-picker
        v-model="dateRange"
        type="daterange"
        value-format="YYYY-MM-DD"
        start-placeholder="申请开始日期"
        end-placeholder="申请结束日期"
        aria-label="按申请时间筛选"
      />
    </div>
    <p v-if="error" role="alert">{{ error }}</p>
    <section v-loading="loading">
      <p v-if="!loading && !rows.length">
        {{
          view === 'queue'
            ? '当前没有可处理的申请。待定位申请由平台管理员处理。'
            : '没有符合条件的申请。'
        }}
      </p>
      <article v-for="row in rows" :key="row.request.id">
        <div class="row-head">
          <strong>{{
            row.request.target?.name || row.request.input.clusterName || row.request.input.application
          }}</strong>
          <span class="status-pill" :class="statusClass(row.request.status)">{{
            requestStatus[row.request.status] || row.request.status
          }}</span>
        </div>
        <p>申请人 {{ applicantText(row) }}</p>
        <p class="faint small">
          {{ row.request.target?.namespace || row.request.input.namespace || 'Namespace 待定位' }} ·
          {{ row.request.actions.join('、') }} · 申请于 {{ time(row.request.createdAt) }}
        </p>
        <el-button :disabled="!!pending" @click="open(row.request.id)">查看并处理</el-button>
      </article>
      <el-button
        :disabled="offset === 0 || loading || !!pending"
        @click="changePage(-20)"
        >上一页</el-button
      ><el-button
        :disabled="rows.length < 20 || loading || !!pending"
        @click="changePage(20)"
        >下一页</el-button
      >
    </section>
    <el-dialog
      :model-value="!!selected"
      title="处理申请"
      width="min(680px, 94vw)"
      :show-close="!pending && !saving"
      :close-on-press-escape="!pending && !saving"
      :close-on-click-modal="false"
      @close="selected = null"
    >
      <template v-if="selected">
        <p>
          申请 {{ selected.request.id }} · 版本 {{ selected.request.version }} ·
          {{ requestStatus[selected.request.status] }}
        </p>
        <el-descriptions class="identity-grid" :column="1" border>
          <el-descriptions-item label="用户名">{{
            applicantIdentity?.username || '未记录'
          }}</el-descriptions-item>
          <el-descriptions-item label="显示名">{{
            applicantIdentity?.displayName || '未记录'
          }}</el-descriptions-item>
          <el-descriptions-item label="登录来源">{{
            applicantIdentity ? sourceLabel(applicantIdentity.source) : '未记录'
          }}</el-descriptions-item>
          <el-descriptions-item label="内部 ID">{{ selected.applicantId }}</el-descriptions-item>
        </el-descriptions>
        <p v-if="selected.applicantSnapshotMissing" class="faint small">
          旧记录缺少申请时身份快照，以上为当前账号信息，不代表申请当时的姓名。
        </p>
        <p>
          目标：{{
            selected.request.target?.name || selected.request.input.clusterName || '待定位'
          }}
          / {{ selected.request.target?.namespace || selected.request.input.namespace || '待定位' }}
        </p>
        <p>
          业务：{{ selected.request.input.application }} ·
          {{ selected.request.input.environment }} · {{ selected.request.input.team }}
        </p>
        <p>用途：{{ selected.request.input.reason }}</p>
        <p>
          请求动作：{{ selected.request.actions.join('、') }}；请求期限：{{
            durationLabel(selected.request.input.longTerm, selected.request.input.durationDays)
          }}
        </p>
        <p v-if="selected.maxExpiresAt">
          当前委派来源最晚至 {{ time(selected.maxExpiresAt) }}，不足整天时按此时刻截断批准期限。
        </p>
        <p>
          按请求全期计算，已有覆盖：{{ selected.coveredActions?.join('、') || '无' }}；待补足：{{
            selected.missingActions?.join('、') || '无'
          }}。最终签发前重新核验。
        </p>
        <p v-if="selected.request.approval">
          审批结果：{{ selected.request.approval.namespace }} ·
          {{ selected.request.approval.actions.join('、') }} ·
          {{
            selected.request.approval.longTerm
              ? '长期有效'
              : `期限至 ${time(selected.request.approval.expiresAt)}`
          }}
        </p>
        <p>
          本单授权状态：<span class="status-pill" :class="grantStateClass">{{
            grantStateLabels[grantState]
          }}</span>
        </p>
        <el-button
          v-if="auth.role === 'admin' && applicantIdentity"
          size="small"
          @click="openUserPermissions"
          >前往该用户权限管理</el-button
        >
        <section class="timeline-section" aria-labelledby="review-timeline">
          <h3 id="review-timeline">处理记录</h3>
          <ol class="timeline">
            <li v-for="event in selected.request.timeline" :key="event.version">
              <div>
                {{ time(event.at) }} · {{ eventLabels[event.event] || event.event }} ·
                {{ requestStatus[event.status] || event.status }}
              </div>
              <div class="faint small">
                操作人：{{
                  event.actor
                    ? `${accountLabel(event.actor)}（${sourceLabel(event.actor.source)}）`
                    : '身份未记录（旧记录）'
                }}
              </div>
              <div v-if="event.note">{{ event.note }}</div>
              <div
                v-if="event.status === 'approved' && selected.request.approval"
                class="faint small"
              >
                批准范围：{{ selected.request.approval.namespace }} ·
                {{ selected.request.approval.actions.join('、') }}
              </div>
            </li>
          </ol>
        </section>
        <p>
          读取包含范围内 Secret 诊断读取资格，具体 Secret/key 仍需逐次真人同意。
          创建与运维包含在授权范围内申请执行容器命令的能力。每次执行均须真人审批。命令可能读取挂载凭据、修改文件或访问其他服务，Kubernetes RBAC 无法约束容器内的具体行为。
        </p>
        <p v-if="!requestsEnabled" role="status">自助申请写入当前关闭，已有申请和授权保留。</p>
        <form
          v-if="requestsEnabled && isRequestOpen(selected.request.status)"
          @submit.prevent="decide"
        >
          <fieldset :disabled="!!pending || saving">
            <legend>处理决定</legend>
            <label for="decision-action">操作</label
            ><select id="decision-action" v-model="form.action">
              <option v-if="selected.request.status === 'pending_review'" value="approve">
                批准或缩小后批准
              </option>
              <option v-if="auth.role === 'admin'" value="resolve">
                定位或变更目标，交本人确认
              </option>
              <option value="request_info">要求补充</option>
              <option value="reject">拒绝</option>
            </select>
            <template v-if="form.action === 'resolve'"
              ><label for="decision-cluster">内部目标（仅处理人可见）</label
              ><select id="decision-cluster" v-model="form.clusterId">
                <option value="">选择集群</option>
                <option v-for="cluster in clusters" :key="cluster.id" :value="cluster.id">
                  {{ cluster.name }}
                </option></select
              ><label for="decision-name">可公开且可区分的目标名称</label
              ><input id="decision-name" v-model="form.publicName" maxlength="100" /><label
                for="decision-namespace"
                >具体 Namespace</label
              ><input id="decision-namespace" v-model="form.namespace" maxlength="63" /><label
                ><input v-model="disclose" type="checkbox" />确认以上名称和 Namespace
                可以向申请人公开；无法安全区分时应要求补充</label
              ></template
            >
            <template v-if="form.action === 'approve'"
              ><label v-for="cap in approvableCapabilities" :key="cap"
                ><input v-model="form.capabilities" type="checkbox" :value="cap" />{{
                  capabilityLabels[cap]
                }}</label
              >
              <p>
                本次动作：{{
                  requestActions(form.capabilities).join('、')
                }}。不得增加原申请之外的动作。
              </p>
              <label>批准期限</label>
              <el-radio-group v-model="form.longTerm">
                <el-radio :value="false">限时使用</el-radio>
                <el-radio
                  :value="true"
                  :disabled="!selected.request.input.longTerm || !selected.canApproveLongTerm"
                  >长期使用</el-radio
                >
              </el-radio-group>
              <template v-if="!form.longTerm">
                <label for="decision-days">限时天数</label
                ><el-input-number
                  id="decision-days"
                  v-model="form.durationDays"
                  :min="1"
                  :max="selected.maxDurationDays ?? selected.request.input.durationDays"
                />
              </template>
              <p v-if="form.longTerm">
                长期授权不设到期时间，你可随时撤销；委派处理人不能签发长期授权。
              </p>
              <p v-else>
                限时申请只能维持或缩短期限。已有授权不延长。按批准全期补足不足动作；委派来源变更、撤销或到期后，派生授权立即按当前来源失效。
              </p></template
            >
            <label for="decision-note">公开处理说明</label
            ><textarea
              id="decision-note"
              v-model="form.note"
              maxlength="2000"
              rows="3"
              placeholder="不要填写隐藏资产清单、密钥或完整日志"
            />
          </fieldset>
          <p v-if="error" role="alert">{{ error }}</p>
          <el-button native-type="submit" type="primary" :loading="saving">{{
            pending ? '重试原决定' : '确认处理'
          }}</el-button>
        </form>
      </template>
    </el-dialog>
  </main>
</template>

<style scoped>
.review-page {
  max-width: 1040px;
  margin: auto;
  padding: 24px;
  color: var(--app-strong, var(--text-primary));
}
p {
  line-height: 1.7;
  overflow-wrap: anywhere;
}
.faint {
  color: var(--app-muted, var(--el-text-color-secondary));
}
.small {
  font-size: 12px;
}
.identity-grid {
  margin-bottom: 12px;
}
.view-bar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  margin: 16px 0 12px;
}
.history-filters {
  display: grid;
  grid-template-columns: minmax(240px, 2fr) minmax(130px, 1fr) minmax(240px, 1.4fr);
  gap: 10px;
  margin-bottom: 12px;
}
.row-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
}
.status-pill {
  display: inline-flex;
  align-items: center;
  flex: none;
  padding: 2px 8px;
  border-radius: 999px;
  font-size: 11px;
  line-height: 1.5;
  background: var(--el-fill-color-light);
  color: var(--el-text-color-secondary);
}
.status-pill.ok {
  background: var(--el-color-success-light-9);
  color: var(--el-color-success);
}
.status-pill.warn {
  background: var(--el-color-warning-light-9);
  color: var(--el-color-warning);
}
.status-pill.danger {
  background: var(--el-color-danger-light-9);
  color: var(--el-color-danger);
}
.timeline-section {
  margin: 16px 0;
}
.timeline {
  display: grid;
  gap: 10px;
  padding-left: 20px;
  margin: 8px 0;
}
.timeline li {
  padding-left: 4px;
}
article {
  padding: 16px;
  margin: 12px 0;
  border: 1px solid var(--app-border, var(--border-color, #64748b));
  background: var(--app-surface, transparent);
  border-radius: var(--app-radius, 12px);
}
fieldset {
  display: grid;
  gap: 12px;
  border: 1px solid var(--border-color, #64748b);
  padding: 16px;
}
input,
select,
textarea {
  font: inherit;
  padding: 8px;
  max-width: 100%;
  color: var(--el-text-color-primary);
  background: var(--el-fill-color-blank);
  border: 1px solid var(--el-border-color);
  border-radius: 5px;
}
@media (max-width: 900px) {
  .history-filters {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }
}
@media (max-width: 639px) {
  .review-page {
    padding: 12px;
  }
  .view-bar,
  .row-head {
    align-items: flex-start;
    flex-direction: column;
  }
  .history-filters {
    grid-template-columns: minmax(0, 1fr);
  }
}
</style>
