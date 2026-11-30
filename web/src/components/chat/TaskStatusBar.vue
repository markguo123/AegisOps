<script setup lang="ts">
import { computed, ref, useId, watch } from 'vue'

import type { ChatInteraction, ChatTurn } from '@/api/chat'
import { planCurrentLabel, planProgress } from '@/chat/store'
import PlanChecklist from './PlanChecklist.vue'

/**
 * §12.3 底部任务栏（待办样式）：只依据 Agent 明确声明的任务进度清单。
 * - 有明确多步计划：收起一行「正在{当前项} · 已完成 d/t」，可展开待办清单、可停止；
 * - 等待确认：无论有无计划都优先显示等待原因，并给出定位到当前确认卡的入口；
 * - 空闲 / 简单查询（无计划）：整条隐藏，底部无空栏占位；
 * - 已完成 / 已停止 / 失败：移除底栏，清单最后状态随本轮消息保留（TurnBlock）；
 * - 停止请求在途：保留底栏显示停止进展，停止按钮置灰避免重复提交。
 * 不从工具调用记录推算计划或完成数（工具细节属于 §12.1「查看过程」）。
 */
const props = defineProps<{
  turn: ChatTurn | undefined
  pending: ChatInteraction | null
  stopping: boolean
}>()

const emit = defineEmits<{
  (e: 'stop'): void
  (e: 'locate', interactionId: string): void
}>()

const panelId = useId()
const open = ref(false)
const active = computed(
  () =>
    props.turn?.status === 'running' ||
    props.turn?.status === 'waiting' ||
    props.turn?.status === 'pending',
)
const waiting = computed(
  () => props.turn?.status === 'waiting' || (active.value && props.pending !== null),
)
const plan = computed(() => {
  const candidate = props.turn?.plan
  return candidate && candidate.items.length ? candidate : null
})
/** 终态与空闲一律收起；停止请求在途时保留，让用户看到停止进展。 */
const visible = computed(() => props.stopping || waiting.value || (active.value && plan.value !== null))
watch(visible, (shown) => {
  if (!shown) open.value = false
})

const progress = computed(() => planProgress(plan.value))

const waitText = computed(() => {
  if (props.pending?.kind === 'question' || props.turn?.wait_reason === 'question') {
    return '等待补充信息'
  }
  if (props.pending?.operation === 'secret.read' || props.turn?.wait_reason === 'secret') {
    return '等待读取确认'
  }
  return '等待确认'
})

/** 收起态文案：等待优先；有计划时显示当前项与真实完成计数。 */
const indicator = computed(() => {
  if (props.stopping) return { tone: 'waiting', text: '正在停止…' }
  if (waiting.value) return { tone: 'waiting', text: waitText.value }
  const current = planCurrentLabel(plan.value)
  const count = `已完成 ${progress.value.done}/${progress.value.total}`
  return { tone: 'running', text: current ? `正在${current} · ${count}` : `任务进度 · ${count}` }
})

/** 等待态定位入口：指向当前请求的确认卡（interaction_id 是稳定锚点）。 */
const locateId = computed(() => (waiting.value ? (props.pending?.interaction_id ?? '') : ''))
const locateLabel = computed(() =>
  props.pending?.kind === 'question' ? '去回答' : '查看确认卡',
)
const canStop = computed(() => active.value && !waiting.value)

function handleFocusOut(event: FocusEvent): void {
  if (
    event.currentTarget instanceof HTMLElement &&
    !event.currentTarget.contains(event.relatedTarget as Node | null)
  ) {
    open.value = false
  }
}
</script>

<template>
  <div
    v-if="visible"
    class="task-status"
    @focusout="handleFocusOut"
    @keydown.esc.stop="open = false"
  >
    <div v-if="open && plan" :id="panelId" class="task-popover">
      <div class="task-panel">
        <PlanChecklist :plan="plan" />
      </div>
    </div>
    <div class="task-bar">
      <button
        v-if="plan"
        type="button"
        class="task-trigger"
        :aria-expanded="open"
        :aria-controls="open ? panelId : undefined"
        @click="open = !open"
      >
        <span class="task-dot" :class="indicator.tone" aria-hidden="true" />
        <span class="task-text">{{ indicator.text }}</span>
        <span class="task-caret" :class="{ open }" aria-hidden="true">⌃</span>
      </button>
      <span v-else class="task-trigger static" role="status">
        <span class="task-dot" :class="indicator.tone" aria-hidden="true" />
        <span class="task-text">{{ indicator.text }}</span>
      </span>
      <button
        v-if="locateId"
        type="button"
        class="task-action locate"
        @click="emit('locate', locateId)"
      >
        {{ locateLabel }}
      </button>
      <button
        v-if="canStop || stopping"
        type="button"
        class="task-action stop"
        :disabled="stopping"
        @click="emit('stop')"
      >
        {{ stopping ? '停止中…' : '停止' }}
      </button>
    </div>
  </div>
</template>

<style scoped>
.task-status {
  position: relative;
}
.task-bar {
  display: flex;
  align-items: center;
  gap: 6px;
}
.task-trigger {
  display: flex;
  align-items: center;
  gap: 7px;
  padding: 5px 9px;
  border: 1px solid transparent;
  border-radius: 6px;
  background: transparent;
  color: var(--app-text);
  font-size: 12px;
  cursor: pointer;
}
.task-trigger.static {
  cursor: default;
}
.task-trigger:not(.static):hover,
.task-trigger[aria-expanded='true'] {
  border-color: var(--app-border);
  background: var(--app-surface);
}
.task-text {
  max-width: 46vw;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.task-caret {
  flex: none;
  color: var(--app-muted);
  transition: transform 0.16s ease;
}
.task-caret.open {
  transform: rotate(180deg);
}
.task-action {
  flex: none;
  padding: 4px 10px;
  border: 1px solid var(--app-border);
  border-radius: 999px;
  background: var(--app-surface);
  color: var(--app-muted);
  font-size: 11.5px;
  cursor: pointer;
}
.task-action:hover:not(:disabled) {
  border-color: var(--app-accent);
  color: var(--app-accent);
}
.task-action.locate {
  border-color: var(--app-warning-border, var(--app-border));
  color: var(--app-warning);
}
.task-action.locate:hover {
  border-color: var(--app-warning);
  color: var(--app-warning);
}
.task-action.stop:hover:not(:disabled) {
  border-color: var(--app-danger);
  color: var(--app-danger);
}
.task-action:disabled {
  cursor: progress;
  opacity: 0.6;
}
.task-popover {
  position: absolute;
  z-index: 5;
  inset-block-end: 100%;
  inset-inline-start: 50%;
  transform: translateX(-50%);
  inline-size: min(360px, 78vw);
  padding-block-end: 7px;
}
.task-panel {
  border: 1px solid var(--app-border);
  border-radius: 10px;
  background: var(--app-surface);
  box-shadow: var(--app-shadow);
}
.task-dot {
  width: 7px;
  height: 7px;
  border-radius: 50%;
  background: var(--app-muted);
  flex: none;
}
.task-dot.running {
  background: var(--app-accent);
  animation: task-pulse 1.2s 300ms ease-in-out infinite;
}
.task-dot.waiting {
  background: var(--app-warning);
}
@keyframes task-pulse {
  50% {
    opacity: 0.35;
  }
}
@media (prefers-reduced-motion: reduce) {
  .task-dot.running {
    animation: none;
  }
  .task-caret {
    transition: none;
  }
}
@media (max-width: 640px) {
  .task-status {
    position: static;
  }
  .task-text {
    max-width: 40vw;
  }
}
</style>