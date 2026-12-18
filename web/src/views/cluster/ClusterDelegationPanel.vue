<script setup lang="ts">
import { reactive, ref } from 'vue'
import { ElMessage } from 'element-plus'
import { createClusterDelegation, getClusterDelegations, revokeClusterDelegation } from '@/api/clusters'

const props = defineProps<{ clusterId: string; clusterName: string }>()
const visible = ref(false)
const busy = ref(false)
const result = ref<Awaited<ReturnType<typeof getClusterDelegations>> | null>(null)
const form = reactive({ username: '', namespaces: [] as string[], actions: [] as string[], days: 1, reason: '' })

async function perform(action: () => Promise<void>): Promise<void> {
  if (busy.value) return
  busy.value = true
  try {
    await action()
  } catch (error) {
    ElMessage.error(error instanceof Error ? error.message : '集群委派操作失败')
  } finally {
    busy.value = false
  }
}

async function refresh(): Promise<void> {
  result.value = await getClusterDelegations(props.clusterId)
}

function open(): void {
  void perform(async () => {
    await refresh()
    visible.value = true
  })
}

function submit(): void {
  if (!form.username.trim() || !form.reason.trim() || !form.namespaces.length || !form.actions.length) {
    ElMessage.warning('请填写用户名、原因、命名空间和动作')
    return
  }
  const expiry = new Date()
  expiry.setUTCDate(expiry.getUTCDate() + form.days)
  const parentExpiry = result.value?.binding.expiresAt
  if (parentExpiry && expiry.getTime() > Date.parse(parentExpiry)) {
    ElMessage.warning('委派期限不能超过集群角色绑定期限')
    return
  }
  void perform(async () => {
    await createClusterDelegation(props.clusterId, {
      username: form.username.trim(), reason: form.reason.trim(),
      namespaces: form.namespaces, actions: form.actions, expiresAt: expiry.toISOString(),
    })
    form.username = ''
    form.reason = ''
    ElMessage.success('委派已生效')
    await refresh()
  })
}

function revoke(id: string): void {
  void perform(async () => {
    await revokeClusterDelegation(props.clusterId, id)
    ElMessage.success('已撤销此委派')
    await refresh()
  })
}
</script>

<template>
  <el-button :loading="busy && !visible" @click="open">成员与权限</el-button>
  <el-dialog v-model="visible" :title="`${clusterName} · 成员与权限`" width="min(620px, 95vw)" append-to-body>
    <template v-if="result">
      <el-form label-position="top" @submit.prevent="submit">
        <el-form-item label="普通用户名">
          <el-input v-model="form.username" maxlength="128" placeholder="输入完整用户名" />
        </el-form-item>
        <el-form-item label="命名空间">
          <el-select v-model="form.namespaces" multiple placeholder="选择可委派范围">
            <el-option v-for="ns in result.binding.delegationPolicy.namespaces" :key="ns" :label="ns" :value="ns" />
          </el-select>
        </el-form-item>
        <el-form-item label="动作">
          <el-checkbox-group v-model="form.actions">
            <el-checkbox v-for="action in result.binding.delegationPolicy.actions" :key="action" :value="action">{{ action }}</el-checkbox>
          </el-checkbox-group>
          <small>读取权限包含 Secret 读取资格，仍需按专用流程逐次同意。</small>
        </el-form-item>
        <el-form-item label="有效期（天）">
          <el-input-number v-model="form.days" :min="1" :max="result.binding.delegationPolicy.maxDays" />
        </el-form-item>
        <el-form-item label="原因"><el-input v-model="form.reason" maxlength="2048" /></el-form-item>
        <el-button type="primary" native-type="submit" :loading="busy">授予权限</el-button>
      </el-form>
      <h3>已签发的委派</h3>
      <p v-if="!result.items.length">暂无委派。</p>
      <ul v-else>
        <li v-for="grant in result.items" :key="grant.id">
          {{ grant.userId }} · {{ grant.namespaces.join('、') }} · {{ grant.actions.join('、') }}
          <span>{{ grant.revokedAt ? '已撤销' : new Date(grant.expiresAt).toLocaleString() }}</span>
          <el-button v-if="!grant.revokedAt && Date.parse(grant.expiresAt) > Date.now()"
            type="danger" text :disabled="busy" @click="revoke(grant.id)">撤销</el-button>
        </li>
      </ul>
    </template>
  </el-dialog>
</template>
