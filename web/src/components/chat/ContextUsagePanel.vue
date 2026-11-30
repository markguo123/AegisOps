<script setup lang="ts">
import { computed } from 'vue'

import type { ChatContextBudget } from '@/api/chat'
import { computeContextUsage, formatUsagePercent, formatUsageTokens } from '@/utils/contextUsage'

/**
 * §12.2 上下文使用量面板：首行「上下文使用量 + 百分比」，下方细进度条，
 * 再列「总量 / 已用 / 剩余」。数值全部来自同一份预算快照（computeContextUsage），
 * 前端不另算分母；估算值标「约」，无有效总量时百分比与剩余显示「—」、进度条空态。
 */
const props = withDefaults(
  defineProps<{
    budget: ChatContextBudget | null | undefined
    running?: boolean
  }>(),
  { running: false },
)

const usage = computed(() => computeContextUsage(props.budget))
const percentText = computed(() =>
  usage.value.percent === null
    ? '—'
    : `${usage.value.estimated ? '约 ' : ''}${formatUsagePercent(usage.value.percent)}`,
)
/** 进度条宽度裁剪到 0-100；超出预算时颜色转危险色，数值仍如实展示。 */
const fill = computed(() => Math.min(100, Math.max(0, usage.value.percent ?? 0)))
const tone = computed<'idle' | 'ok' | 'warn' | 'danger'>(() => {
  if (!usage.value.valid) return 'idle'
  const percent = usage.value.percent ?? 0
  if (percent >= 100) return 'danger'
  if (percent >= 85) return 'warn'
  return 'ok'
})
const sourceText = computed(() => {
  if (!props.budget) return '暂无可展示的请求预算'
  if (props.budget.unavailable) return '网关未返回预算，暂无法计算使用量'
  if (!usage.value.valid) return '本轮没有可用的输入预算'
  return usage.value.estimated ? '本地估算 · 尚未取得网关计量' : '网关计量 · 本轮实际请求'
})
const detailText = computed(() => {
  const { window, outputReserve } = usage.value
  if (!window) return ''
  return `模型窗口 ${window.toLocaleString('en-US')} · 输出预留 ${outputReserve.toLocaleString('en-US')}`
})
</script>

<template>
  <section class="context-usage" :class="tone" aria-label="上下文使用量">
    <header class="usage-head">
      <span class="usage-title">上下文使用量</span>
      <span class="usage-percent">{{ percentText }}</span>
    </header>
    <div
      class="usage-track"
      role="progressbar"
      :aria-valuenow="usage.valid ? Math.round(fill) : undefined"
      aria-valuemin="0"
      aria-valuemax="100"
      aria-label="上下文使用率"
    >
      <span class="usage-fill" :style="{ inlineSize: `${fill}%` }" />
    </div>
    <dl class="usage-rows">
      <div class="usage-row">
        <dt>总量</dt>
        <dd>{{ usage.valid ? formatUsageTokens(usage.total) : '—' }}</dd>
      </div>
      <div class="usage-row">
        <dt>已用</dt>
        <dd>{{ usage.valid ? formatUsageTokens(usage.used, usage.estimated) : '—' }}</dd>
      </div>
      <div class="usage-row">
        <dt>剩余</dt>
        <dd class="usage-remaining">{{ usage.valid ? formatUsageTokens(usage.remaining) : '—' }}</dd>
      </div>
    </dl>
    <footer class="usage-foot">
      <span class="usage-source">{{ sourceText }}</span>
      <span v-if="detailText" class="usage-detail">{{ detailText }}</span>
      <span v-if="!running && usage.valid" class="usage-detail">上次请求快照</span>
    </footer>
  </section>
</template>

<style scoped>
.context-usage {
  inline-size: min(280px, 78vw);
  display: flex;
  flex-direction: column;
  gap: 8px;
  font-size: 12px;
  color: var(--app-text);
}

.usage-head {
  display: flex;
  align-items: baseline;
  justify-content: space-between;
  gap: 12px;
}

.usage-title {
  color: var(--app-muted);
  font-size: 12px;
  letter-spacing: 0.02em;
}

.usage-percent {
  font-family: var(--app-mono);
  font-size: 14px;
  font-weight: 700;
  font-variant-numeric: tabular-nums;
  color: var(--app-accent-2);
}

.context-usage.warn .usage-percent {
  color: var(--app-warning);
}

.context-usage.danger .usage-percent {
  color: var(--app-danger);
}

.context-usage.idle .usage-percent {
  color: var(--app-faint);
}

/* 细进度条：底轨用中性软色，亮/暗主题都能与填充区分 */
.usage-track {
  position: relative;
  block-size: 4px;
  border-radius: 999px;
  background: var(--app-neutral-soft);
  box-shadow: inset 0 0 0 1px var(--app-hairline);
  overflow: hidden;
}

.usage-fill {
  display: block;
  block-size: 100%;
  border-radius: 999px;
  background: linear-gradient(90deg, var(--app-accent), var(--app-accent-2));
  box-shadow: 0 0 10px -3px var(--app-accent-2);
  transition: inline-size 0.24s ease;
}

.context-usage.warn .usage-fill {
  background: linear-gradient(90deg, var(--app-accent-2), var(--app-warning));
}

.context-usage.danger .usage-fill {
  background: linear-gradient(90deg, var(--app-warning), var(--app-danger));
}

.context-usage.idle .usage-fill {
  background: var(--app-faint);
  box-shadow: none;
}

.usage-rows {
  display: flex;
  flex-direction: column;
  gap: 4px;
  margin: 0;
}

.usage-row {
  display: flex;
  align-items: baseline;
  justify-content: space-between;
  gap: 12px;
}

.usage-row dt {
  color: var(--app-muted);
}

.usage-row dd {
  margin: 0;
  text-align: end;
  font-family: var(--app-mono);
  font-variant-numeric: tabular-nums;
  color: var(--app-text);
}

.usage-remaining {
  color: var(--app-accent-2);
}

.usage-foot {
  display: flex;
  flex-direction: column;
  gap: 2px;
  padding-top: 6px;
  border-top: 1px solid var(--app-hairline);
  color: var(--app-faint);
  font-size: 11px;
  line-height: 1.5;
}

@media (prefers-reduced-motion: reduce) {
  .usage-fill {
    transition: none;
  }
}
</style>