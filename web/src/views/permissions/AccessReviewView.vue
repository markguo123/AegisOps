<script setup lang="ts">
import { computed, onMounted, reactive, ref } from 'vue'
import { useAuthStore } from '@/stores/auth'
import { ApiRequestError } from '@/api/request'
import { listClusters } from '@/api/clusters'
import type { Cluster } from '@/api/types'
import {
  capabilityLabels,
  decideRequest,
  isRequestOpen,
  requestActions,
  requestCapabilities,
  requestStatus,
  reviewQueue,
  reviewRequest,
  type AdminAccessRequest,
  type Capability,
  type RequestDecision,
} from '@/api/access'

const auth = useAuthStore()
const requestsEnabled = ref(true)
const rows = ref<AdminAccessRequest[]>([])
const offset = ref(0)
const loading = ref(false)
const saving = ref(false)
const error = ref('')
const selected = ref<AdminAccessRequest | null>(null)
const clusters = ref<Cluster[]>([])
const disclose = ref(false)
const form = reactive({
  action: 'approve' as RequestDecision['action'],
  clusterId: '',
  publicName: '',
  namespace: '',
  capabilities: [] as Capability[],
  durationDays: 7,
  note: '',
})
const pending = ref<{ key: string; id: string; body: RequestDecision } | null>(null)
const approvableCapabilities = computed(() =>
  (['diagnose', 'operate', 'exec'] as Capability[]).filter((c) =>
    requestActions([c]).every((a) => selected.value?.request.actions.includes(a)),
  ),
)
async function load() {
  loading.value = true
  error.value = ''
  try {
    rows.value = await reviewQueue(offset.value)
  } catch (e) {
    error.value = e instanceof Error ? e.message : '申请队列加载失败'
  } finally {
    loading.value = false
  }
}
function changePage(delta: number) { offset.value = Math.max(0, offset.value + delta); void load() }
async function open(id: string) {
  error.value = ''
  try {
    selected.value = await reviewRequest(id)
    const r = selected.value.request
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
      durationDays: Math.min(
        r.input.durationDays,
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
      Object.assign(body, { capabilities: [...form.capabilities], durationDays: form.durationDays })
    pending.value = { id: selected.value.request.id, key: crypto.randomUUID(), body }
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
      <h1>权限申请处理</h1>
      <p>仅展示当前有资格处理的申请，禁止本人自审。申请信息不提供聊天历史访问资格。</p>
      <el-button :disabled="!!pending" @click="load">刷新队列</el-button>
    </header>
    <p v-if="error" role="alert">{{ error }}</p>
    <section v-loading="loading">
      <p v-if="!loading && !rows.length">当前没有可处理的申请。待定位申请由平台管理员处理。</p>
      <article v-for="row in rows" :key="row.request.id">
        <strong>{{
          row.request.target?.name || row.request.input.clusterName || row.request.input.application
        }}</strong>
        <p>
          申请人 {{ row.applicantId }} · {{ requestStatus[row.request.status] }} ·
          {{ row.request.actions.join('、') }}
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
        <p>
          申请人：{{ selected.applicantId }}；目标：{{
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
            selected.request.input.durationDays
          }}
          天
        </p>
        <p v-if="selected.maxExpiresAt">当前委派来源最晚至 {{ new Date(selected.maxExpiresAt).toLocaleString('zh-CN') }}，不足整天时按此时刻截断批准期限。</p>
        <p>
          按请求全期计算，已有覆盖：{{ selected.coveredActions?.join('、') || '无' }}；待补足：{{
            selected.missingActions?.join('、') || '无'
          }}。最终签发前重新核验。
        </p>
        <p>
          read 包含范围内 Secret 诊断读取资格，具体 Secret/key 仍需逐次真人同意；operate
          具备变更能力，exec 包含 operate 依赖。批准不替代执行审批。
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
              <label for="decision-days">批准期限（天）</label
              ><input
                id="decision-days"
                v-model.number="form.durationDays"
                type="number"
                min="1"
                :max="selected.maxDurationDays ?? selected.request.input.durationDays"
              />
              <p>
                已有授权不延长。按批准全期补足不足动作；委派来源变更、撤销或到期后，派生授权立即按当前来源失效。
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
  color: var(--text-primary);
}
p {
  line-height: 1.7;
  overflow-wrap: anywhere;
}
article {
  padding: 16px;
  margin: 12px 0;
  border: 1px solid var(--border-color, #64748b);
  border-radius: 12px;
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
@media (max-width: 639px) {
  .review-page {
    padding: 12px;
  }
}
</style>
