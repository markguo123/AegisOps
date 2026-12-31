<script setup lang="ts">
import { computed, ref } from 'vue'
import type { TurnItem } from './turn'
import ProcessStep from './ProcessStep.vue'

/**
 * §12.1「查看过程」：每轮回答的可折叠过程入口。展开后按发生顺序渲染
 * 步骤行（图标 + 动作名称 + 简短摘要）；步骤顺序与标签来自同一份规范
 * 条目，实时过程与刷新后的历史一致。完成后默认收起，手动开合优先。
 */
const props = withDefaults(
  defineProps<{
    items: TurnItem[]
    completed: boolean
    failed: boolean
    turnKey: string
    sessionId?: string
    reportDone?: boolean
    collapseAll?: number
    expandAll?: number
  }>(),
  { sessionId: '', reportDone: false, collapseAll: 0, expandAll: 0 },
)
const manual = ref<boolean | null>(null)
const open = computed(() => manual.value ?? (!props.completed || props.failed || issues.value > 0))
const tools = computed(() => props.items.filter((item) => item.type === 'tool'))
const issues = computed(
  () =>
    tools.value.filter(
      (item) =>
        item.type === 'tool' && (!['running', 'done'].includes(item.data.status)),
    ).length,
)
const current = computed(() => tools.value.find(item => item.data.status === 'running')?.data.shortName)
</script>

<template>
  <section class="process-group">
    <button class="process-heading" type="button" :aria-expanded="open" @click="manual = !open">
      <span class="caret">{{ open ? '⌄' : '›' }}</span>
      <span>{{ current && !completed ? `正在执行 · ${current}` : '查看过程' }}</span>
      <span v-if="tools.length" class="detail">
        {{ tools.length }} 次工具调用
      </span>
      <span v-if="issues" class="issues">{{ issues }} 项异常或受限</span>
      <span v-if="failed" class="issues">已中断</span>
    </button>
    <div v-if="open" class="process-content">
      <ProcessStep
        v-for="item in items"
        :key="item.data.key"
        :item="item"
        :turn-key="turnKey"
        :session-id="sessionId"
        :report-done="reportDone"
        :collapse-all="collapseAll"
        :expand-all="expandAll"
      />
    </div>
  </section>
</template>

<style scoped>
.process-group {
  min-width: 0;
}
.process-heading {
  display: flex;
  align-items: center;
  gap: 10px;
  width: 100%;
  border: 0;
  background: transparent;
  color: var(--app-muted);
  padding: 10px 0;
  text-align: left;
  cursor: pointer;
  font: inherit;
  font-size: 12px;
}
.process-heading:hover {
  color: var(--app-text);
}
.caret {
  width: 12px;
  font-size: 18px;
}
.detail {
  color: var(--app-faint);
}
.issues {
  color: var(--app-warning, #d9a441);
}
.process-content {
  display: flex;
  flex-direction: column;
  gap: 2px;
  border-left: 1px solid var(--app-border);
  margin-left: 5px;
  padding: 0 0 8px 12px;
}
</style>