<script setup lang="ts">
import { computed, ref } from 'vue'
import { useRouter } from 'vue-router'
import {
  requestCapabilities,
  type AccessRequestInput,
  type RequestCapabilities,
} from '@/api/access'
import AccessRequestForm from '@/views/permissions/AccessRequestForm.vue'
import { randomUuid } from '@/utils/uuid'

const props = defineProps<{ result: unknown; toolKey: string }>()
const router = useRouter()
const open = ref(false)
const loading = ref(false)
const pending = ref(false)
const error = ref('')
const saved = ref(false)
const policy = ref<RequestCapabilities | null>(null)
const submissionKey = ref('')
function onSaved() { saved.value = true; open.value = false }
const prefill = computed(() => {
  const result = props.result as { kind?: string; draft?: Record<string, unknown> } | null
  if (result?.kind !== 'access_request_draft' || !result.draft) return null
  const input: Partial<AccessRequestInput> = {}
  for (const field of ['clusterName', 'namespace', 'application', 'environment', 'team'] as const) {
    const value = result.draft[field]
    if (typeof value === 'string' && value.length <= 200) input[field] = value
  }
  return input
})
async function show() {
  loading.value = true
  error.value = ''
  try {
    policy.value = await requestCapabilities()
    if (policy.value.requestsEnabled === false) {
      error.value = '自助申请入口当前关闭，可从我的权限查看已有记录'
      return
    }
    if (!policy.value.canApply) {
      error.value = '平台管理员请在用户与权限中直接管理授权'
      return
    }
    // Persist only a random deduplication token, never form content or chat.
    const storageKey = `aegisops_access_draft:${props.toolKey}`
    try {
      submissionKey.value = sessionStorage.getItem(storageKey) || randomUuid()
      sessionStorage.setItem(storageKey, submissionKey.value)
    } catch {
      submissionKey.value ||= randomUuid()
    }
    open.value = true
  } catch (e) {
    error.value = e instanceof Error ? e.message : '申请表加载失败'
  } finally {
    loading.value = false
  }
}
</script>

<template>
  <section v-if="prefill" class="request-draft-card">
    <p>权限申请草稿，仅含当前用户明确提供的字段。尚未提交，理由、能力和期限需在表单中确认。</p>
    <el-button v-if="!saved" :loading="loading" @click="show">编辑并确认申请</el-button
    ><el-button text @click="router.push('/app/permissions')">查看我的权限与申请</el-button>
    <p v-if="saved" role="status">申请已提交，可在我的权限中跟踪进度。</p>
    <p v-if="error" role="status">{{ error }}</p>
    <el-dialog
      v-model="open"
      title="确认权限申请草稿"
      width="min(640px, 94vw)"
      append-to-body
      :close-on-click-modal="false"
      :close-on-press-escape="!pending"
      :show-close="!pending"
      destroy-on-close
    >
      <AccessRequestForm
        v-if="policy && open"
        :policy="policy"
        :prefill="prefill"
        :submission-key="submissionKey"
        @pending="pending = $event"
        @saved="onSaved"
      />
    </el-dialog>
  </section>
</template>

<style scoped>
.request-draft-card {
  padding: 12px 16px;
}
p {
  line-height: 1.7;
}
</style>
