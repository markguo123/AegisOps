<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { ArrowDown, DataAnalysis, Document, Operation, Search } from '@element-plus/icons-vue'

import type { TurnItem } from './turn'
import { toolActionLabel } from './turn'
import ToolCallCard from './ToolCallCard.vue'
import ReasoningPanel from './ReasoningPanel.vue'
import MarkdownView from './MarkdownView.vue'

/**
 * §12.1「查看过程」步骤行：左侧动作图标 + 动作名称 + 简短摘要。
 * 摘要只取可向用户展示的事件内容（后端 summary / 过程正文首行），
 * 不在前端另算工具摘要（ADR-034）。点击行展开完整详情（工具卡 /
 * 推理正文 / 过程说明），长名称在详情里完整可见。
 */

const props = withDefaults(
  defineProps<{
    item: TurnItem
    turnKey: string
    sessionId?: string
    reportDone?: boolean
    collapseAll?: number
    expandAll?: number
  }>(),
  { sessionId: '', reportDone: false, collapseAll: 0, expandAll: 0 },
)

/** 过程正文 → 面向用户的一行进展（首个非空行，压缩空白，截断保留可读）。 */
function progressLine(text: string): string {
  const line = text
    .split('\n')
    .map((part) => part.replace(/\s+/g, ' ').trim())
    .find((part) => part !== '')
  if (!line) return ''
  return line.length > 80 ? `${line.slice(0, 80)}…` : line
}

function skillNameOf(params: unknown): string {
  if (params && typeof params === 'object' && !Array.isArray(params)) {
    const name = (params as Record<string, unknown>).name
    if (typeof name === 'string' && name) return name
  }
  return ''
}

const icon = computed(() => {
  if (props.item.type !== 'tool') return DataAnalysis
  if (props.item.data.name === 'list_skills') return Search
  if (props.item.data.name === 'fetch_skill') return Document
  return Operation
})

const label = computed(() => {
  if (props.item.type === 'tool') return toolActionLabel(props.item.data.name)
  return '分析'
})

const summary = computed(() => {
  if (props.item.type === 'reasoning') {
    return progressLine(props.item.data.text) || (props.item.data.streaming ? '正在思考…' : '')
  }
  if (props.item.type === 'report') {
    return progressLine(props.item.data.text) || (props.item.data.streaming ? '正在整理…' : '')
  }
  if (props.item.type !== 'tool') return ''
  const data = props.item.data
  if (data.name === 'fetch_skill') {
    return skillNameOf(data.params) || data.summary || ''
  }
  if (data.summary) return data.summary
  if (data.status === 'running') return '执行中…'
  if (data.status === 'error') return data.error || '执行失败'
  if (data.status === 'boundary') return data.error || '平台边界：命令未被执行'
  if (data.status === 'transient') return data.error || '临时失败，可重试'
  return ''
})

/** 行右缘状态点：与工具卡同源的状态语义（D6 四态）。 */
const tone = computed<'running' | 'done' | 'boundary' | 'transient' | 'error' | 'unknown'>(() => {
  if (props.item.type === 'tool') return props.item.data.status
  if (props.item.type === 'reasoning' || props.item.type === 'report') {
    return props.item.data.streaming ? 'running' : 'done'
  }
  return 'done'
})

// 异常/边界/临时失败/结果未知的步骤默认展开详情（对齐工具卡默认展开）；其余默认收起为摘要行。
const abnormal = computed(
  () =>
    tone.value === 'error' ||
    tone.value === 'unknown' ||
    tone.value === 'boundary' ||
    tone.value === 'transient',
)
const touched = ref(false)
const open = ref(abnormal.value)
watch(abnormal, (value) => {
  if (value && !touched.value) open.value = true
})

function toggle(): void {
  touched.value = true
  open.value = !open.value
}

const anchor = computed(() => `step-${props.turnKey}-${props.item.data.key}`)
</script>

<template>
  <div :id="anchor" class="process-step" :class="tone">
    <button type="button" class="step-row" :aria-expanded="open" @click="toggle">
      <el-icon class="step-icon" :class="tone"><component :is="icon" /></el-icon>
      <span class="step-label">{{ label }}</span>
      <span v-if="summary" class="step-summary" :title="summary">· {{ summary }}</span>
      <span class="step-dot" :class="tone" aria-hidden="true" />
      <el-icon class="step-caret" :class="{ open }"><ArrowDown /></el-icon>
    </button>
    <!-- v-show 保留详情实例：锚点定位、折叠记忆与 DOM 顺序在收起时依然稳定 -->
    <div v-show="open" class="step-detail">
      <ToolCallCard
        v-if="item.type === 'tool'"
        :tool="item.data"
        :session-id="sessionId"
        :auto-open="true"
        :report-done="reportDone"
        :collapse-all="collapseAll"
        :expand-all="expandAll"
      />
      <ReasoningPanel
        v-else-if="item.type === 'reasoning'"
        embedded
        :text="item.data.text"
        :streaming="item.data.streaming"
      />
      <div v-else-if="item.type === 'report'" class="step-commentary">
        <MarkdownView :text="item.data.text" />
      </div>
    </div>
  </div>
</template>

<style scoped>
.process-step {
  min-width: 0;
  scroll-margin-top: 56px;
}

.step-row {
  display: flex;
  align-items: center;
  gap: 8px;
  width: 100%;
  padding: 5px 8px;
  border: 0;
  border-radius: 6px;
  background: transparent;
  color: var(--app-text);
  font: inherit;
  font-size: 12px;
  text-align: left;
  cursor: pointer;
}

.step-row:hover {
  background: var(--app-surface-hover);
}

.step-icon {
  flex: none;
  font-size: 14px;
  color: var(--app-muted);
}

.step-icon.running {
  color: var(--app-accent);
}

.step-icon.error {
  color: var(--app-danger);
}

.step-icon.unknown {
  color: var(--app-warning);
}

.step-icon.transient {
  color: var(--app-warning);
}

.step-label {
  flex: none;
  font-weight: 650;
}

.step-summary {
  flex: 1;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  color: var(--app-muted);
}

.step-dot {
  flex: none;
  width: 6px;
  height: 6px;
  border-radius: 50%;
  background: var(--app-success);
}

.step-dot.running {
  background: var(--app-accent);
  animation: step-pulse 1.2s ease-in-out infinite;
}

.step-dot.error {
  background: var(--app-danger);
}

.step-dot.unknown {
  background: var(--app-warning);
}

.step-dot.boundary {
  background: var(--app-muted);
}

.step-dot.transient {
  background: var(--app-warning);
}

.step-caret {
  flex: none;
  color: var(--app-faint);
  transition: transform 0.18s ease;
}

.step-caret.open {
  transform: rotate(180deg);
}

.step-detail {
  padding: 4px 0 6px 22px;
}

.step-commentary {
  color: var(--app-muted);
  font-size: 12.5px;
  line-height: 1.65;
}

@keyframes step-pulse {
  50% {
    opacity: 0.35;
  }
}

@media (prefers-reduced-motion: reduce) {
  .step-dot.running {
    animation: none;
  }
  .step-caret {
    transition: none;
  }
}
</style>