<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import {
  accessNotifications,
  actOnRequest,
  capabilityLabels,
  isRequestOpen,
  myAccess,
  myRequest,
  myRequests,
  requestCapabilities,
  requestStatus,
  type AccessNotification,
  type AccessRequest,
  type MyAccess,
  type RequestCapabilities,
} from '@/api/access'
import AccessRequestForm from './AccessRequestForm.vue'

const route = useRoute()
const router = useRouter()
const access = ref<MyAccess[]>([])
const requests = ref<AccessRequest[]>([])
const policy = ref<RequestCapabilities | null>(null)
const accessError = ref('')
const requestsError = ref('')
const error = ref('')
const loading = ref(false)
const requestLoading = ref(false)
const offset = ref(0)
const showForm = ref(false)
const editing = ref<AccessRequest | undefined>()
const pendingSubmission = ref(false)
const knownNamespaces = computed(() => [
  ...new Set(
    access.value.flatMap((c) => c.namespaces.map((n) => n.namespace)).filter((n) => n !== '*'),
  ),
])
const detail = ref<AccessRequest | null>(null)
const busy = ref(false)
const notifications = ref<AccessNotification[]>([])
const notificationError = ref('')
const notificationLabels: Record<string, string> = {
  approve: '申请已批准',
  reject: '申请已拒绝',
  resolve: '请确认定位结果',
  request_info: '请补充申请信息',
}
const approvalCurrent = computed(() => {
  const approved = detail.value?.approval
  if (!approved) return { canChat: false, missing: [] as string[] }
  const rules =
    access.value
      .find((c) => c.clusterId === approved.clusterId)
      ?.rules.filter(
        (r) =>
          r.scopeType === 'namespace' &&
          (r.namespaces.includes(approved.namespace) || r.namespaces.includes('*')) &&
          (!r.expiresAt || Date.parse(r.expiresAt) > Date.now()),
      ) ?? []
  const actions = new Set(rules.flatMap((r) => r.actions))
  return { canChat: actions.has('read'), missing: approved.actions.filter((a) => !actions.has(a)) }
})
const time = (v?: string | null) => (v ? new Date(v).toLocaleString('zh-CN') : '无固定到期时间')
async function loadAccess() {
  accessError.value = ''
  try {
    access.value = await myAccess()
  } catch (e) {
    accessError.value = e instanceof Error ? e.message : '权限加载失败'
  }
}
async function loadRequests() {
  requestLoading.value = true
  requestsError.value = ''
  try {
    requests.value = await myRequests(offset.value)
  } catch (e) {
    requestsError.value = e instanceof Error ? e.message : '申请加载失败'
  } finally {
    requestLoading.value = false
  }
}
async function loadNotifications() {
  notificationError.value = ''
  try {
    notifications.value = await accessNotifications()
  } catch (e) {
    notificationError.value = e instanceof Error ? e.message : '通知加载失败，请从申请详情恢复'
  }
}
async function load() {
  loading.value = true
  error.value = ''
  try {
    await Promise.all([loadAccess(), loadRequests(), loadNotifications(), requestCapabilities().then(value => { policy.value = value }).catch(e => { error.value = e instanceof Error ? e.message : '申请入口加载失败，已有权限和记录仍可查看' })])
    if (route.query.apply === '1' && policy.value?.canApply) {
      editing.value = undefined
      showForm.value = true
      await router.replace({ path: route.path })
    }
  } catch (e) {
    error.value = e instanceof Error ? e.message : '页面加载失败'
  } finally {
    loading.value = false
  }
}
async function openDetail(row: Pick<AccessRequest, 'id'>) {
  error.value = ''
  try {
    detail.value = await myRequest(row.id)
    await loadAccess()
  } catch (e) {
    error.value = e instanceof Error ? e.message : '详情加载失败'
  }
}
async function act(action: 'confirm' | 'withdraw') {
  if (!detail.value || busy.value) return
  busy.value = true
  error.value = ''
  try {
    detail.value = await actOnRequest(detail.value.id, detail.value.version, action)
    await Promise.all([loadRequests(), loadAccess()])
  } catch (e) {
    if (detail.value) await openDetail(detail.value)
    error.value = e instanceof Error ? e.message : '操作失败'
  } finally {
    busy.value = false
  }
}
function saved(value: AccessRequest) {
  showForm.value = false
  detail.value = value
  editing.value = undefined
  offset.value = 0
  void loadRequests()
}
function supplement() {
  if (!detail.value) return
  editing.value = detail.value
  detail.value = null
  showForm.value = true
}
function apply() {
  editing.value = undefined
  showForm.value = true
}
function changePage(delta: number) { offset.value = Math.max(0, offset.value + delta); void loadRequests() }
onMounted(load)
</script>

<template>
  <main class="permissions-page" v-loading="loading">
    <header>
      <div>
        <h1>我的权限</h1>
        <p>查看当前范围、申请所需能力并跟踪进度。实际使用仍核验平台授权与 Kubernetes RBAC。</p>
      </div>
      <el-button v-if="policy?.canApply" type="primary" @click="apply">申请权限</el-button>
    </header>
    <p v-if="error" role="alert">{{ error }} <el-button text @click="load">重试</el-button></p>
    <section aria-labelledby="notifications-title">
      <h2 id="notifications-title">站内通知</h2>
      <p v-if="notificationError" role="status">{{ notificationError }}</p>
      <p v-else-if="!notifications.length">暂无申请处理通知。</p>
      <p v-for="notice in notifications" :key="notice.id">
        {{ time(notice.createdAt) }} · {{ notificationLabels[notice.event] || '申请状态已更新' }}
        <el-button text @click="openDetail({ id: notice.requestId })">查看申请</el-button>
      </p>
      <el-button text @click="loadNotifications">刷新通知</el-button>
    </section>
    <section aria-labelledby="access-title">
      <h2 id="access-title">已有权限</h2>
      <p v-if="accessError" role="status">
        {{ accessError }} <el-button text @click="loadAccess">重试</el-button>
      </p>
      <p v-else-if="!access.length">暂无可用集群范围。你可以继续通用对话，或申请所需权限。</p>
      <article v-for="cluster in access" :key="cluster.clusterId" class="access-card">
        <h3>{{ cluster.name }}</h3>
        <p v-for="(rule, index) in cluster.rules" :key="index">
          {{ rule.scopeType === 'cluster' ? '集群对象' : rule.namespaces.join('、') }}：{{
            rule.actions.join('、')
          }}
          · {{ time(rule.expiresAt) }}
        </p>
        <div v-for="scope in cluster.namespaces" :key="scope.namespace">
          <p v-for="cap in scope.capabilities" :key="cap.id">
            {{ scope.namespace }} · {{ capabilityLabels[cap.id] }} · 有效至
            {{ time(cap.expiresAt) }}
          </p>
        </div>
        <el-button
          @click="router.push({ path: '/app/chat', query: { cluster: cluster.clusterId } })"
          >开始集群对话</el-button
        >
      </article>
      <el-button text @click="loadAccess">刷新权限</el-button>
    </section>
    <section aria-labelledby="requests-title" v-loading="requestLoading">
      <h2 id="requests-title">我的申请</h2>
      <p v-if="requestsError" role="status">
        {{ requestsError }} <el-button text @click="loadRequests">重试</el-button>
      </p>
      <p v-else-if="!requests.length">暂无申请记录。</p>
      <article v-for="row in requests" :key="row.id" class="request-card">
        <div>
          <strong>{{
            row.target?.name || row.input.clusterName || row.input.application || '待定位目标'
          }}</strong>
          <p>
            {{ row.target?.namespace || row.input.namespace || 'Namespace 待定位' }} ·
            {{ requestStatus[row.status] || row.status }} · {{ time(row.updatedAt) }}
          </p>
        </div>
        <el-button @click="openDetail(row)">查看进度</el-button>
      </article>
      <el-button
        :disabled="offset === 0 || requestLoading"
        @click="changePage(-20)"
        >上一页</el-button
      ><el-button
        :disabled="requests.length < 20 || requestLoading"
        @click="changePage(20)"
        >下一页</el-button
      >
    </section>
    <el-dialog
      v-model="showForm"
      title="申请权限"
      width="min(640px, 94vw)"
      :close-on-click-modal="false"
      :show-close="!pendingSubmission"
      :close-on-press-escape="!pendingSubmission"
      destroy-on-close
    >
      <AccessRequestForm
        v-if="policy && showForm"
        :policy="policy"
        :existing="editing"
        :namespaces="knownNamespaces"
        @pending="pendingSubmission = $event"
        @saved="saved"
      />
    </el-dialog>
    <el-dialog
      :model-value="!!detail"
      title="申请进度"
      width="min(640px, 94vw)"
      @close="detail = null"
    >
      <template v-if="detail"
        ><p>
          申请 {{ detail.id }} · 版本 {{ detail.version }} · {{ requestStatus[detail.status] }}
        </p>
        <p>
          {{ detail.target?.name || detail.input.clusterName || '待定位' }} /
          {{ detail.target?.namespace || detail.input.namespace || '待定位' }}
        </p>
        <p>{{ detail.actions.join('、') }} · {{ detail.input.durationDays }} 天</p>
        <p>{{ detail.input.reason }}</p>
        <p>包含 read 即具备范围内 Secret 诊断读取资格，具体 Secret/key 仍需逐次真人同意。</p>
        <section v-if="detail.approval">
          <h3>实际批准范围</h3>
          <p>
            {{ detail.approval.namespace }} · {{ detail.approval.actions.join('、') }} · 本单期限至
            {{ time(detail.approval.expiresAt) }}
          </p>
          <p v-if="Date.parse(detail.approval.expiresAt) <= Date.now()">
            本单批准期限已到；如仍有权限，来自其他有效依据。
          </p>
          <p v-if="approvalCurrent.missing.length">
            当前已不具备的批准动作：{{
              approvalCurrent.missing.join('、')
            }}。到期或撤权不改变申请决定。
          </p>
          <p v-else>当前具备所批准的动作，实际执行前仍重新核验。</p>
          <el-button
            v-if="approvalCurrent.canChat"
            @click="
              router.push({ path: '/app/chat', query: { cluster: detail.approval.clusterId } })
            "
            >开始集群对话</el-button
          ><el-button text @click="loadAccess">刷新当前权限</el-button>
        </section>
        <ol>
          <li v-for="event in detail.timeline" :key="event.version">
            {{ time(event.at) }} · {{ requestStatus[event.status] }} · {{ event.note }}
          </li>
        </ol>
        <el-button
          v-if="detail.status === 'pending_confirmation'"
          :loading="busy"
          @click="act('confirm')"
          >确认当前目标和版本</el-button
        >
        <el-button
          v-if="['needs_info', 'pending_location', 'pending_confirmation'].includes(detail.status)"
          @click="supplement"
          >补充或修改</el-button
        >
        <el-button v-if="isRequestOpen(detail.status)" :loading="busy" @click="act('withdraw')"
          >撤回申请</el-button
        >
        <p v-if="error" role="alert">{{ error }}</p>
      </template>
    </el-dialog>
  </main>
</template>

<style scoped>
.permissions-page {
  max-width: 1040px;
  margin: auto;
  padding: 24px;
  color: var(--text-primary);
}
header,
.request-card {
  display: flex;
  justify-content: space-between;
  align-items: center;
  gap: 16px;
}
header {
  flex-wrap: wrap;
}
h1 {
  margin: 0;
}
p {
  line-height: 1.7;
  overflow-wrap: anywhere;
}
section {
  margin-top: 28px;
}
article {
  border: 1px solid var(--border-color, #64748b);
  border-radius: 12px;
  padding: 16px;
  margin: 12px 0;
}
@media (max-width: 639px) {
  .permissions-page {
    padding: 12px;
  }
  .request-card {
    align-items: flex-start;
    flex-direction: column;
  }
}
</style>
