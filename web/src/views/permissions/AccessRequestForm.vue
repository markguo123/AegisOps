<script setup lang="ts">
import { computed, onMounted, reactive, ref, watch } from 'vue'
import { ApiRequestError } from '@/api/request'
import {
  accessCatalog,
  actOnRequest,
  capabilityLabels,
  requestActions,
  submitAccessRequest,
  type AccessRequest,
  type AccessRequestInput,
  type CatalogEntry,
  type RequestCapabilities,
} from '@/api/access'

const props = defineProps<{
  policy: RequestCapabilities
  existing?: AccessRequest
  namespaces?: string[]
  prefill?: Partial<AccessRequestInput>
  submissionKey?: string
}>()
const emit = defineEmits<{ saved: [value: AccessRequest]; pending: [value: boolean] }>()
const catalog = ref<CatalogEntry[]>([])
const catalogError = ref('')
const catalogLoading = ref(false)
const targetValue = ref(props.existing?.input.entryId || props.existing?.input.clusterName || '')
const input = reactive<AccessRequestInput>(
  props.existing
    ? JSON.parse(JSON.stringify(props.existing.input))
    : {
        entryId: '',
        catalogVersion: 0,
        clusterName: '',
        namespace: '',
        application: '',
        environment: '',
        team: '',
        capabilities: ['diagnose'],
        durationDays: props.policy.defaultDurationDays,
        longTerm: false,
        reason: '',
      },
)
input.longTerm = Boolean(input.longTerm)
const limitedDays = ref(
  input.longTerm || !input.durationDays ? props.policy.defaultDurationDays : input.durationDays,
)
const durationMode = computed<'limited' | 'long_term'>({
  get: () => (input.longTerm ? 'long_term' : 'limited'),
  set: (mode) => {
    if (mode === 'long_term') {
      if (!input.longTerm && input.durationDays > 0) limitedDays.value = input.durationDays
      input.longTerm = true
      input.durationDays = 0
      return
    }
    input.longTerm = false
    input.durationDays = Math.min(
      limitedDays.value || props.policy.defaultDurationDays,
      props.policy.maxDurationDays,
    )
  },
})
watch(
  () => input.durationDays,
  (value) => {
    if (!input.longTerm && value > 0) limitedDays.value = value
  },
)
if (!props.existing && props.prefill) {
  for (const field of ['clusterName', 'namespace', 'application', 'environment', 'team'] as const)
    input[field] = props.prefill[field] || ''
  targetValue.value = input.clusterName
}
const uncertain = ref(Boolean(input.application) || !input.namespace)
const reviewing = ref(false)
const saving = ref(false)
const error = ref('')
const submission = ref<{ input: AccessRequestInput; key: string } | null>(null)
const selectedEntry = ref<CatalogEntry | null>(null)
const staleEntry = computed(() =>
  catalog.value.find((e) => e.entryId === input.entryId && e.version !== input.catalogVersion),
)
const actions = computed(() => requestActions(input.capabilities))
let searchSequence = 0
async function loadCatalog(q = '') {
  const sequence = ++searchSequence
  catalogLoading.value = true
  catalogError.value = ''
  try {
    const rows = await accessCatalog(q)
    if (sequence === searchSequence) catalog.value = rows
  } catch (e) {
    if (sequence === searchSequence)
      catalogError.value = e instanceof Error ? e.message : '目录加载失败'
  } finally {
    if (sequence === searchSequence) catalogLoading.value = false
  }
}
function chooseTarget(value: string | null | undefined) {
  value = value || ''
  selectedEntry.value = catalog.value.find((e) => e.entryId === value) ?? null
  input.entryId = selectedEntry.value?.entryId || ''
  input.catalogVersion = selectedEntry.value?.version || 0
  input.clusterName = selectedEntry.value?.name || value
}
function toggleCapability(value: 'diagnose' | 'operate' | 'exec', checked: boolean) {
  const next = new Set(input.capabilities)
  if (checked) {
    next.add(value)
    if (value === 'exec') next.add('operate')
  } else {
    next.delete(value)
    if (value === 'operate') next.delete('exec')
  }
  input.capabilities = [...next]
}
function preview() {
  error.value = ''
  if (
    (!input.clusterName.trim() && !input.application.trim() && !input.entryId) ||
    !input.reason.trim() ||
    !input.capabilities.length
  ) {
    error.value = '请填写目标或应用信息、选择能力并填写用途'
    return
  }
  if (input.namespace && !/^[a-z0-9]([-a-z0-9]*[a-z0-9])?$/.test(input.namespace)) {
    error.value = 'Namespace 必须是具体名称，不支持通配符'
    return
  }
  if (!input.longTerm && (input.durationDays < 1 || input.durationDays > props.policy.maxDurationDays)) {
    error.value = '申请期限超出允许范围'
    return
  }
  reviewing.value = true
}
// newSubmissionKey 生成幂等键；非 HTTPS 的内网地址下 crypto.randomUUID 不可用，
// 需回退到 getRandomValues/随机数，避免提交抛错导致按钮一直转圈。
function newSubmissionKey() {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    try {
      return crypto.randomUUID()
    } catch {
      // 非安全上下文会抛错，走下方回退
    }
  }
  const bytes = new Uint8Array(16)
  if (typeof crypto !== 'undefined' && typeof crypto.getRandomValues === 'function') {
    crypto.getRandomValues(bytes)
  } else {
    for (let i = 0; i < bytes.length; i++) bytes[i] = Math.floor(Math.random() * 256)
  }
  bytes[6] = (bytes[6] & 0x0f) | 0x40
  bytes[8] = (bytes[8] & 0x3f) | 0x80
  const hex = Array.from(bytes, (b) => b.toString(16).padStart(2, '0')).join('')
  return `${hex.slice(0, 8)}-${hex.slice(8, 12)}-${hex.slice(12, 16)}-${hex.slice(16, 20)}-${hex.slice(20)}`
}
async function submit() {
  if (saving.value) return
  saving.value = true
  error.value = ''
  emit('pending', true)
  try {
    if (!submission.value)
      submission.value = {
        input: JSON.parse(JSON.stringify(input)) as AccessRequestInput,
        key: props.submissionKey || newSubmissionKey(),
      }
    const result = props.existing
      ? await actOnRequest(
          props.existing.id,
          props.existing.version,
          'supplement',
          submission.value.input,
        )
      : await submitAccessRequest(submission.value.input, submission.value.key)
    submission.value = null
    emit('pending', false)
    emit('saved', result)
  } catch (e) {
    error.value = e instanceof Error ? e.message : '提交未确认，请重试原申请'
    if (e instanceof ApiRequestError && [400, 403, 404, 409].includes(e.status)) {
      submission.value = null
      emit('pending', false)
    }
  } finally {
    saving.value = false
  }
}
onMounted(() => loadCatalog())
</script>

<template>
  <form class="request-form" @submit.prevent="reviewing ? submit() : preview()">
    <p>
      首期每单申请一个集群、一个具体
      Namespace。找不到目录条目时，可手填名称或应用信息，交由管理员定位。
    </p>
    <div v-if="!reviewing">
      <label for="request-cluster">集群</label>
      <el-select
        id="request-cluster"
        v-model="targetValue"
        filterable
        allow-create
        clearable
        remote
        :remote-method="loadCatalog"
        :loading="catalogLoading"
        placeholder="搜索公开目录或输入名称"
        @change="chooseTarget"
      >
        <el-option
          v-for="entry in catalog"
          :key="entry.entryId"
          :value="entry.entryId"
          :label="`${entry.name} · ${entry.environment || '未标注环境'} · ${entry.entryId.slice(0, 6)}`"
        />
      </el-select>
      <p v-if="catalogError" role="status">
        目录加载失败：{{ catalogError }} <el-button text @click="loadCatalog()">重试</el-button>
      </p>
      <p v-else-if="!catalogLoading && !catalog.length">
        目录中暂无匹配条目，可手填名称或应用信息。
      </p>
      <p v-if="selectedEntry">{{ selectedEntry.purpose }} {{ selectedEntry.instructions }}</p>
      <p v-if="staleEntry" role="status">
        目录条目已变更，请重新核对名称和说明。<el-button text @click="chooseTarget(input.entryId)"
          >使用当前条目并重新确认</el-button
        >
      </p>
      <label for="request-namespace">Namespace（未知可留空）</label>
      <input
        id="request-namespace"
        v-model="input.namespace"
        list="request-known-namespaces"
        :maxlength="63"
        placeholder="具体名称，不支持 *"
      />
      <datalist id="request-known-namespaces">
        <option v-for="ns in namespaces" :key="ns" :value="ns" />
      </datalist>
      <el-checkbox v-model="uncertain">不确定应用位置 / 补充业务信息</el-checkbox>
      <section v-if="uncertain" aria-label="业务信息">
        <label for="request-application">应用或业务系统</label
        ><el-input id="request-application" v-model="input.application" :maxlength="200" />
        <label for="request-environment">环境</label
        ><el-input id="request-environment" v-model="input.environment" :maxlength="100" />
        <label for="request-team">团队（可选）</label
        ><el-input id="request-team" v-model="input.team" :maxlength="100" />
      </section>
      <fieldset>
        <legend>申请能力</legend>
        <el-checkbox
          v-for="capability in policy.requestCapabilities"
          :key="capability"
          :model-value="input.capabilities.includes(capability)"
          @change="toggleCapability(capability, Boolean($event))"
          >{{ capabilityLabels[capability] }}</el-checkbox
        >
      </fieldset>
      <p v-if="input.capabilities.includes('exec')">
        容器内诊断包含创建与运维资格，可产生变更；单次 exec 仍受执行策略和审批约束。
      </p>
      <fieldset>
        <legend>申请期限</legend>
        <el-radio-group v-model="durationMode">
          <el-radio value="limited">限时使用</el-radio>
          <el-radio value="long_term">长期使用</el-radio>
        </el-radio-group>
        <template v-if="durationMode === 'limited'">
          <label for="request-days">限时天数</label>
          <el-input-number
            id="request-days"
            v-model="input.durationDays"
            :min="1"
            :max="policy.maxDurationDays"
          />
        </template>
        <p v-else>
          长期申请不设到期时间。管理员可批准为长期或限时，限时申请只能维持或缩短期限。
        </p>
      </fieldset>
      <label for="request-reason">用途与理由</label
      ><el-input
        id="request-reason"
        v-model="input.reason"
        type="textarea"
        :maxlength="2000"
        :rows="3"
        placeholder="不要粘贴密钥或完整日志"
      />
    </div>
    <section v-else aria-label="提交前确认">
      <h3>确认申请</h3>
      <p>目标：{{ input.clusterName || '待定位' }} / {{ input.namespace || 'Namespace 待定位' }}</p>
      <p v-if="input.application">
        应用：{{ input.application }} · {{ input.environment }} · {{ input.team }}
      </p>
      <p>
        能力：{{ input.capabilities.map((c) => capabilityLabels[c]).join('、') }}；实际动作：{{
          actions.join('、')
        }}
      </p>
      <p>
        申请期限：{{
          input.longTerm ? '长期使用（不设到期时间）' : `${input.durationDays} 天`
        }}（从批准时起，限时申请的实际期限受审批和委派限制）
      </p>
      <p>用途：{{ input.reason }}</p>
      <p>手填名称仅按原文受理，不确认资产是否存在。目标待定位时，管理员定位后还需你确认。</p>
    </section>
    <p class="risk-note">
      Namespace read 包含该范围 Secret 诊断读取资格；每个具体 Secret/key
      仍须逐次真人同意。批准不替代操作审批，也不会自动执行先前指令。
    </p>
    <p v-if="error" role="alert">{{ error }}</p>
    <p v-if="submission && !saving" role="status">
      提交结果尚未确认。重试会复用原内容与提交标识，避免重复申请。
    </p>
    <div class="form-actions">
      <el-button v-if="reviewing" :disabled="saving || !!submission" @click="reviewing = false"
        >返回修改</el-button
      >
      <el-button type="primary" native-type="submit" :loading="saving">{{
        reviewing ? (submission ? '重试原申请' : '确认提交') : '预览并确认'
      }}</el-button>
    </div>
  </form>
</template>

<style scoped>
.request-form {
  display: grid;
  gap: 12px;
  color: var(--text-primary);
}
.request-form > div:not(.form-actions),
.request-form section {
  display: grid;
  gap: 10px;
}
.request-form p {
  margin: 0;
  line-height: 1.7;
  overflow-wrap: anywhere;
}
.request-form .el-select {
  width: 100%;
}
fieldset {
  display: grid;
  gap: 10px;
  border: 1px solid var(--border-color, #64748b);
  border-radius: 8px;
  padding: 12px;
}
fieldset .el-radio-group {
  display: flex;
  flex-wrap: wrap;
  gap: 8px 20px;
}
fieldset :deep(.el-radio) {
  margin-right: 0;
}
.risk-note {
  padding: 12px;
  border-left: 3px solid var(--el-color-warning);
  background: var(--el-fill-color-light);
}
.form-actions {
  display: flex;
  justify-content: flex-end;
  gap: 10px;
}
</style>
