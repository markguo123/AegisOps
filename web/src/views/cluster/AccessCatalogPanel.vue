<script setup lang="ts">
import { onMounted, ref } from 'vue'
import {
  catalogConfiguration,
  requestCapabilities,
  saveCatalog,
  type CatalogConfiguration,
} from '@/api/access'

const props = defineProps<{ clusterId: string }>()
const value = ref<CatalogConfiguration | null>(null)
const enabled = ref(false)
const loading = ref(false)
const saving = ref(false)
const error = ref('')
const success = ref('')
async function load() {
  loading.value = true
  error.value = ''
  success.value = ''
  try {
    enabled.value = (await requestCapabilities()).canConfigureCatalog
    value.value = await catalogConfiguration(props.clusterId)
  } catch (e) {
    error.value = e instanceof Error ? e.message : '目录配置加载失败'
  } finally {
    loading.value = false
  }
}
async function save() {
  if (!value.value || saving.value) return
  saving.value = true
  error.value = ''
  success.value = ''
  try {
    const { name, environment, purpose, instructions, enabled, version } = value.value
    value.value = await saveCatalog(
      props.clusterId,
      { name, environment, purpose, instructions, enabled },
      version,
    )
    success.value = '目录配置已保存'
  } catch (e) {
    error.value = e instanceof Error ? e.message : '保存失败，请刷新版本后重试'
  } finally {
    saving.value = false
  }
}
onMounted(load)
</script>

<template>
  <section v-loading="loading" class="catalog-panel" aria-label="申请目录配置">
    <h3>申请目录</h3>
    <p>
      默认不公开。开启后，所有登录用户都能看到下列公开字段。请勿填写连接地址、凭据或隐藏资产信息。关闭展示不会撤销既有权限。
    </p>
    <p v-if="error" role="alert">
      {{ error }} <el-button text :disabled="saving" @click="load">重新加载配置</el-button>
    </p>
    <p v-if="!loading && !enabled" role="status">目录配置写入当前关闭。</p>
    <form v-if="value && enabled" @submit.prevent="save">
      <el-checkbox v-model="value.enabled">在申请目录中公开展示</el-checkbox>
      <label for="catalog-name">公开名称</label
      ><el-input id="catalog-name" v-model="value.name" :maxlength="100" />
      <label for="catalog-environment">公开环境</label
      ><el-input id="catalog-environment" v-model="value.environment" :maxlength="100" />
      <label for="catalog-purpose">公开用途</label
      ><el-input id="catalog-purpose" v-model="value.purpose" type="textarea" :maxlength="1000" />
      <label for="catalog-instructions">申请说明</label
      ><el-input
        id="catalog-instructions"
        v-model="value.instructions"
        type="textarea"
        :maxlength="2000"
      />
      <el-button type="primary" native-type="submit" :loading="saving" :disabled="loading"
        >保存目录配置</el-button
      >
      <p v-if="success" role="status">{{ success }}</p>
    </form>
  </section>
</template>

<style scoped>
.catalog-panel {
  margin-top: 24px;
  padding-top: 16px;
  border-top: 1px solid var(--border-color, #64748b);
}
form {
  display: grid;
  gap: 10px;
}
p {
  line-height: 1.7;
}
</style>
