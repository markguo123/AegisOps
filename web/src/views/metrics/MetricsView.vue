<script setup lang="ts">
/**
 * V4 P3 D8 生产指标看板：管理员的平台运行口径。
 * 数据全部来自后端对已落库 Turn 的聚合（/chat/metrics），前端只做展示，
 * 不做采样外推；窗口内无终态回合时比率为 0。
 */
import { onMounted, ref } from 'vue'
import { ElMessage } from 'element-plus'
import { Refresh } from '@element-plus/icons-vue'

import { fetchChatMetrics } from '@/api/metrics'
import type { ChatMetrics } from '@/api/metrics'

const metrics = ref<ChatMetrics | null>(null)
const loading = ref(false)
const range = ref('24h')

const WINDOW_OPTIONS = [
  { label: '最近 24 小时', value: '24h' },
  { label: '最近 7 天', value: '168h' },
  { label: '最近 30 天', value: '720h' },
]

function percent(v: number): string {
  return `${(v * 100).toFixed(1)}%`
}

async function load() {
  loading.value = true
  try {
    metrics.value = await fetchChatMetrics(range.value)
  } catch (err) {
    ElMessage.error(err instanceof Error ? err.message : '指标加载失败')
  } finally {
    loading.value = false
  }
}

onMounted(load)
</script>

<template>
  <div class="metrics-view" v-loading="loading">
    <div class="metrics-toolbar">
      <h2>生产指标看板</h2>
      <el-select v-model="range" style="width: 160px" @change="load">
        <el-option v-for="opt in WINDOW_OPTIONS" :key="opt.value" :label="opt.label" :value="opt.value" />
      </el-select>
      <el-button :icon="Refresh" @click="load">刷新</el-button>
    </div>

    <template v-if="metrics">
      <p class="metrics-scope">统计窗口内共 {{ metrics.turns }} 个回合（自 {{ metrics.since }} 起）。</p>
      <div class="metrics-grid">
        <el-card shadow="never">
          <div class="metric-label">零交付率</div>
          <div class="metric-value">{{ percent(metrics.zeroDeliveryRate) }}</div>
          <div class="metric-hint">终态回合中最终答案为空的比例</div>
        </el-card>
        <el-card shadow="never">
          <div class="metric-label">boundary 占比</div>
          <div class="metric-value">{{ percent(metrics.boundaryShare) }}</div>
          <div class="metric-hint">出现过权限/能力边界类失败的回合比例</div>
        </el-card>
        <el-card shadow="never">
          <div class="metric-label">平均工具调用数</div>
          <div class="metric-value">{{ metrics.avgToolCalls.toFixed(1) }}</div>
          <div class="metric-hint">按终态回合平均</div>
        </el-card>
        <el-card shadow="never">
          <div class="metric-label">同义重试率</div>
          <div class="metric-value">{{ percent(metrics.synonymRetryRate) }}</div>
          <div class="metric-hint">被同参拦截的重试 / 工具调用总数</div>
        </el-card>
        <el-card shadow="never">
          <div class="metric-label">审批平均等待</div>
          <div class="metric-value">{{ (metrics.approvalWaitAvgMs / 1000).toFixed(1) }}s</div>
          <div class="metric-hint">按真人审批次数平均</div>
        </el-card>
        <el-card shadow="never">
          <div class="metric-label">截断率</div>
          <div class="metric-value">{{ percent(metrics.truncationRate) }}</div>
          <div class="metric-hint">被截断的工具结果 / 工具调用总数</div>
        </el-card>
        <el-card shadow="never">
          <div class="metric-label">用户「继续」占比</div>
          <div class="metric-value">{{ percent(metrics.continueShare) }}</div>
          <div class="metric-hint">输入为续跑指令的回合比例</div>
        </el-card>
      </div>
    </template>
    <el-empty v-else-if="!loading" description="暂无指标数据" />
  </div>
</template>

<style scoped>
.metrics-view {
  padding: 16px;
}
.metrics-toolbar {
  display: flex;
  align-items: center;
  gap: 12px;
  margin-bottom: 12px;
}
.metrics-toolbar h2 {
  margin: 0;
  margin-right: auto;
  font-size: 18px;
}
.metrics-scope {
  color: var(--el-text-color-secondary);
  font-size: 13px;
}
.metrics-grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(220px, 1fr));
  gap: 12px;
}
.metric-label {
  font-size: 13px;
  color: var(--el-text-color-secondary);
}
.metric-value {
  font-size: 26px;
  font-weight: 600;
  margin: 6px 0;
}
.metric-hint {
  font-size: 12px;
  color: var(--el-text-color-secondary);
}
</style>