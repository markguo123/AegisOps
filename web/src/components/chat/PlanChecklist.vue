<script setup lang="ts">
import { computed } from 'vue'

import type { ChatPlanItem, ChatTurnPlan } from '@/api/chat'
import { planProgress } from '@/chat/store'

/**
 * §12.3 待办样式任务进度清单：底部任务栏展开面板与回合终态留存共用。
 * 只渲染 Agent 明确声明的计划（plan.updated），不从工具调用记录推算；
 * 每项是用户可理解的目标，工具细节留在 §12.1「查看过程」。
 */
const props = withDefaults(
  defineProps<{
    plan: ChatTurnPlan
    /** 是否显示「任务进度 · 已完成 d/t」标题行。 */
    heading?: boolean
  }>(),
  { heading: true },
)

const progress = computed(() => planProgress(props.plan))

const STATUS_META: Record<ChatPlanItem['status'], { icon: string; label: string }> = {
  done: { icon: '✓', label: '已完成' },
  running: { icon: '◉', label: '进行中' },
  pending: { icon: '○', label: '待处理' },
  failed: { icon: '✕', label: '失败' },
  skipped: { icon: '–', label: '已跳过' },
}

function meta(item: ChatPlanItem): { icon: string; label: string } {
  return STATUS_META[item.status] ?? STATUS_META.pending
}
</script>

<template>
  <div class="plan-checklist">
    <div v-if="heading" class="plan-head">
      <span class="plan-title">任务进度</span>
      <span class="plan-count">已完成 {{ progress.done }}/{{ progress.total }}</span>
    </div>
    <ul class="plan-list" aria-label="任务进度清单">
      <li
        v-for="item in plan.items"
        :key="item.id"
        class="plan-row"
        :class="item.status"
      >
        <span class="plan-icon" aria-hidden="true">{{ meta(item).icon }}</span>
        <span class="plan-state">{{ meta(item).label }}</span>
        <span class="plan-text">
          {{ item.title }}
          <span v-if="item.detail" class="plan-detail">{{ item.detail }}</span>
        </span>
      </li>
    </ul>
  </div>
</template>

<style scoped>
.plan-checklist {
  min-width: 0;
}
.plan-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  padding: 9px 12px;
  border-bottom: 1px solid var(--app-border);
}
.plan-title {
  font-size: 12px;
  font-weight: 650;
  color: var(--app-text);
}
.plan-count {
  font-size: 11.5px;
  color: var(--app-muted);
  font-variant-numeric: tabular-nums;
  white-space: nowrap;
}
.plan-list {
  list-style: none;
  margin: 0;
  padding: 4px 12px;
  max-height: min(260px, 36vh);
  overflow: auto;
}
.plan-row {
  display: grid;
  grid-template-columns: 16px auto minmax(0, 1fr);
  gap: 8px;
  align-items: baseline;
  padding: 7px 0;
  font-size: 12px;
}
.plan-row + .plan-row {
  border-top: 1px solid var(--app-border);
}
.plan-icon {
  text-align: center;
  font-size: 12px;
  line-height: 1.4;
  color: var(--app-faint);
}
.plan-state {
  font-size: 11px;
  color: var(--app-muted);
  white-space: nowrap;
}
.plan-text {
  overflow-wrap: anywhere;
  color: var(--app-text);
}
.plan-detail {
  display: block;
  margin-top: 2px;
  font-size: 11px;
  color: var(--app-muted);
}
.plan-row.done .plan-icon {
  color: var(--app-success);
}
.plan-row.done .plan-text {
  color: var(--app-muted);
}
.plan-row.running .plan-icon {
  color: var(--app-accent);
  animation: plan-pulse 1.2s ease-in-out infinite;
}
.plan-row.running .plan-state {
  color: var(--app-accent);
}
.plan-row.failed .plan-icon,
.plan-row.failed .plan-state {
  color: var(--app-danger);
}
.plan-row.skipped .plan-text {
  color: var(--app-faint);
}
@keyframes plan-pulse {
  50% {
    opacity: 0.35;
  }
}
@media (prefers-reduced-motion: reduce) {
  .plan-row.running .plan-icon {
    animation: none;
  }
}
</style>