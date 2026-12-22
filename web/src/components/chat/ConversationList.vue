<script setup lang="ts">
import { computed, ref } from 'vue'
import {
  ChatDotRound,
  Delete,
  Download,
  EditPen,
  Expand,
  Fold,
  MoreFilled,
  Plus,
  Refresh,
  Search,
  Star,
  StarFilled,
} from '@element-plus/icons-vue'

import type { SessionSummary } from '@/api/sessions'
import { formatRelativeTime, sessionStateLabel, sessionStateTone } from '@/utils/format'

const props = defineProps<{
  sessions: SessionSummary[]
  activeId: string | null
  loading: boolean
  failed?: boolean
  collapsed?: boolean
  /** 会话绑定集群的 ID→名称映射；只用于展示，归属与授权仍由后端判定。 */
  clusterNames?: Record<string, string>
  /** 当前登录用户 ID：仅用于区分“我的/他人的”会话，不作为权限判断。 */
  currentUserId?: string
}>()

function clusterLabel(session: SessionSummary): string {
  if (session.mode === 'general') {
    return '通用对话'
  }
  if (!session.clusterId) {
    return ''
  }
  return props.clusterNames?.[session.clusterId] || session.clusterId
}

/** 管理员列表中才可能出现他人会话；普通用户列表只含本人。 */
function isOtherOwner(session: SessionSummary): boolean {
  return Boolean(
    props.currentUserId && session.ownerId && session.ownerId !== props.currentUserId,
  )
}

function ownerLabel(session: SessionSummary): string {
  return session.ownerName || session.ownerId || '未知用户'
}

/** 第二行被 owner 占用时，把完整信息放进 title，避免 ellipsis 后无法核对。 */
function sessionMetaTitle(session: SessionSummary): string {
  const parts = [
    isOtherOwner(session) ? `创建者：${ownerLabel(session)}` : '',
    clusterLabel(session),
    `${session.messageCount} 条消息`,
    formatRelativeTime(session.lastModified),
  ].filter(Boolean)
  return parts.join(' · ')
}

const emit = defineEmits<{
  (e: 'create'): void
  (e: 'select', id: string): void
  (e: 'delete', session: SessionSummary): void
  (e: 'rename', payload: { id: string; name: string }): void
  (e: 'pin', payload: { id: string; pinned: boolean }): void
  (e: 'export', session: SessionSummary): void
  (e: 'refresh'): void
  (e: 'toggle'): void
}>()

const editingId = ref<string | null>(null)
const draftName = ref('')
const keyword = ref('')
const clusterFilter = ref('')
const clusterOptions = computed(() => {
  const ids = new Set(props.sessions.map(s => s.clusterId).filter((id): id is string => Boolean(id)))
  return [...ids].map(id => ({ id, name: props.clusterNames?.[id] || `目标不可用（${id}）` }))
    .sort((a, b) => a.name.localeCompare(b.name, 'zh-CN'))
})

const collapsed = computed(() => props.collapsed === true)

/** P7.5：搜索按标题与会话 id 做大小写不敏感过滤。 */
const filteredSessions = computed(() => {
  const query = keyword.value.trim().toLowerCase()
  return props.sessions.filter(
    (session) =>
      (!clusterFilter.value || (clusterFilter.value === 'general' ? session.mode === 'general' : session.clusterId === clusterFilter.value)) &&
      (!query ||
        session.name.toLowerCase().includes(query) ||
        session.id.toLowerCase().includes(query) ||
        clusterLabel(session).toLowerCase().includes(query) ||
        (session.ownerName ?? '').toLowerCase().includes(query) ||
        (session.ownerId ?? '').toLowerCase().includes(query)),
  )
})

function sessionGroup(session: SessionSummary): string {
  if (session.pinned) return '置顶'
  const date = new Date(session.lastModified).toDateString()
  const yesterday = new Date()
  const today = yesterday.toDateString()
  yesterday.setDate(yesterday.getDate() - 1)
  if (date === today) return '今天'
  if (date === yesterday.toDateString()) return '昨天'
  return '更早'
}

const groups = computed(() => ['置顶', '今天', '昨天', '更早'].map(label => ({
  label,
  entries: filteredSessions.value.filter(session => sessionGroup(session) === label),
})).filter(group => group.entries.length))

function startRename(session: SessionSummary): void {
  editingId.value = session.id
  draftName.value = session.name || session.id
}

function commitRename(id: string): void {
  const name = draftName.value.trim()
  editingId.value = null
  if (!name) {
    return
  }
  emit('rename', { id, name })
}

function cancelRename(): void {
  editingId.value = null
}

function onMenuCommand(session: SessionSummary, command: string): void {
  switch (command) {
    case 'rename':
      startRename(session)
      break
    case 'pin':
      emit('pin', { id: session.id, pinned: !session.pinned })
      break
    case 'export':
      emit('export', session)
      break
    case 'delete':
      emit('delete', session)
      break
  }
}
</script>

<template>
  <aside class="conversation-list" :class="{ collapsed }">
    <div class="list-head">
      <template v-if="!collapsed">
        <div class="list-title">
          <h3>会话</h3>
          <span class="list-count">{{ sessions.length }}</span>
        </div>
        <div class="list-actions">
          <el-tooltip content="刷新">
            <el-button :icon="Refresh" circle plain size="small" @click="emit('refresh')" />
          </el-tooltip>
          <el-tooltip content="新建会话">
            <el-button :icon="Plus" circle type="primary" size="small" @click="emit('create')" />
          </el-tooltip>
        </div>
      </template>
      <template v-else>
        <el-tooltip content="新建会话" placement="right">
          <el-button :icon="Plus" circle type="primary" size="small" @click="emit('create')" />
        </el-tooltip>
      </template>
      <button
        type="button"
        class="ctx-toggle"
        :title="collapsed ? '展开会话栏' : '收起会话栏'"
        @click="emit('toggle')"
      >
        <el-icon><Fold v-if="!collapsed" /><Expand v-else /></el-icon>
      </button>
    </div>

    <select v-if="!collapsed && sessions.length" v-model="clusterFilter" class="cluster-filter" aria-label="按集群筛选会话">
      <option value="">全部环境</option>
      <option value="general">通用对话</option>
      <option v-for="cluster in clusterOptions" :key="cluster.id" :value="cluster.id">{{ cluster.name }}</option>
    </select>
    <el-input
      v-if="!collapsed && sessions.length"
      v-model="keyword"
      class="list-search"
      size="small"
      clearable
      placeholder="搜索会话"
      :prefix-icon="Search"
    />

    <div v-if="!collapsed" v-loading="loading" class="list-body">
      <p v-if="failed" role="status">会话加载失败。 <el-button text @click="emit('refresh')">重试</el-button></p>
      <p v-else-if="sessions.length && !filteredSessions.length">
        没有匹配的会话 <el-button text @click="keyword = ''; clusterFilter = ''">清空条件</el-button>
      </p>
      <section v-for="group in groups" :key="group.label">
        <h3 class="session-group">{{ group.label }}</h3>
        <ul class="session-items">
        <li
          v-for="(session, index) in group.entries"
          :key="session.id"
          class="session-item rise-in"
          :class="{
            active: session.id === activeId,
            pinned: session.pinned,
            'group-start': index === 0 && groups[0]?.label === '置顶' && groups[1]?.label === group.label,
          }"
          @click="emit('select', session.id)"
        >
          <div class="session-main" :tabindex="editingId === session.id ? undefined : 0"
            :role="editingId === session.id ? undefined : 'button'" :aria-current="session.id === activeId ? 'true' : undefined"
            @keydown.enter.self.prevent="emit('select', session.id)"
            @keydown.space.self.prevent="emit('select', session.id)">
            <el-icon class="session-icon"><ChatDotRound /></el-icon>
            <div class="session-text">
              <template v-if="editingId === session.id">
                <el-input
                  v-model="draftName"
                  size="small"
                  maxlength="80"
                  autofocus
                  @keyup.enter="commitRename(session.id)"
                  @keyup.esc="cancelRename"
                  @blur="commitRename(session.id)"
                />
              </template>
              <template v-else>
                <div class="session-top">
                  <el-icon v-if="session.pinned" class="session-pin" title="已置顶"
                    ><StarFilled
                  /></el-icon>
                  <strong class="session-name" :title="session.name || session.id">
                    {{ session.name || session.id }}
                  </strong>
                  <span
                    class="state-pill"
                    :class="`tone-${sessionStateTone(session.state)}`"
                    :title="session.state"
                  >
                    {{ sessionStateLabel(session.state) }}
                  </span>
                </div>
                <p class="session-meta" :title="sessionMetaTitle(session)">
                  <template v-if="isOtherOwner(session)">
                    <span class="session-owner">@{{ ownerLabel(session) }}</span>
                    <span class="faint">· </span>
                  </template>
                  <span v-if="clusterLabel(session)" class="session-cluster" :title="clusterLabel(session)">
                    {{ clusterLabel(session) }} ·
                  </span>
                  <template v-if="!isOtherOwner(session)">
                    {{ session.messageCount }} 条 ·
                  </template>
                  {{ formatRelativeTime(session.lastModified) }}
                </p>
              </template>
            </div>
          </div>
          <div class="session-tools">
            <el-dropdown
              trigger="click"
              placement="bottom-end"
              @click.stop
              @command="(command: string) => onMenuCommand(session, command)"
            >
              <el-button :icon="MoreFilled" circle size="small" text aria-label="会话操作" />
              <template #dropdown>
                <el-dropdown-menu>
                  <el-dropdown-item :icon="session.pinned ? Star : StarFilled" command="pin">
                    {{ session.pinned ? '取消置顶' : '置顶' }}
                  </el-dropdown-item>
                  <el-dropdown-item :icon="EditPen" command="rename">重命名</el-dropdown-item>
                  <el-dropdown-item :icon="Download" command="export">导出 Markdown</el-dropdown-item>
                  <el-dropdown-item :icon="Delete" command="delete" divided>删除</el-dropdown-item>
                </el-dropdown-menu>
              </template>
            </el-dropdown>
          </div>
        </li>
        </ul>
      </section>
    </div>
  </aside>
</template>

<style scoped>
.conversation-list {
  display: flex;
  flex-direction: column;
  gap: 12px;
  height: 100%;
  min-width: 0;
  min-height: 0;
  /* P7.6 海拔：会话列表是玻璃层；右侧发丝线 + 微阴影与聊天画布拉开层级 */
  padding: 16px;
  border: 1px solid var(--app-hairline);
  border-radius: var(--app-radius);
  background: var(--app-surface);
  backdrop-filter: blur(16px) saturate(120%);
  box-shadow: var(--app-panel-shadow);
  overflow: visible;
}

.conversation-list.collapsed {
  padding: 8px 4px;
}

.list-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  padding: 2px 2px 4px;
  flex: none;
}

.list-title {
  display: flex;
  align-items: center;
  gap: 8px;
}

.list-title h3 {
  margin: 0;
  font-size: 14.5px;
  font-weight: 650;
}

.list-count {
  min-width: 18px;
  height: 18px;
  padding: 0 5px;
  border-radius: 9px;
  background: var(--app-accent-soft);
  color: var(--app-text);
  font-size: 11px;
  line-height: 18px;
  text-align: center;
}

.list-actions {
  display: flex;
  gap: 4px;
}

.list-search {
  flex: none;
}
.cluster-filter { width: 100%; flex: none; padding: 7px 9px; border: 1px solid var(--app-hairline); border-radius: 6px; background: var(--app-surface); color: var(--app-text); }

.list-body {
  flex: 1;
  min-height: 0;
  overflow-y: auto;
}

.session-items {
  list-style: none;
  margin: 0;
  padding: 0;
  display: flex;
  flex-direction: column;
  gap: 8px;
}

/* P7.6 会话卡：轻微圆角 + 极弱底；hover 变亮 + 青色发光描边 + 左缘流光 */
.session-item {
  position: relative;
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 10px 12px;
  border: 1px solid transparent;
  border-radius: 8px;
  background: var(--app-card-bg);
  cursor: pointer;
  transition:
    background 0.16s ease,
    border-color 0.16s ease,
    box-shadow 0.16s ease;
}

.session-item:hover {
  background: var(--app-card-bg-hover);
  border-color: var(--app-accent-2-border);
  box-shadow: var(--app-glow-cyan);
}

.session-item:hover::before {
  content: '';
  position: absolute;
  left: 0;
  top: 8%;
  bottom: 8%;
  width: 2px;
  border-radius: 2px;
  background: linear-gradient(180deg, transparent, var(--app-accent-2), transparent);
}

.session-item.active {
  background: var(--app-accent-soft);
  border-color: var(--app-accent-border);
  box-shadow: -6px 0 22px -14px var(--app-accent);
}

.session-item.pinned {
  border-color: var(--app-accent-2-border);
}

/*
 * P7.5：置顶组与普通组之间的分隔带（对齐 DeepSeek 的会话栏分组）。
 * 除了基础 8px 行距，再给首条普通会话加 14px 上外边距，把两段真正拉开；
 * 线条走渐变（两端淡出）而不是通铺实线，在窄侧栏里比均匀细线更清晰也更轻。
 * 用 ::after 承载；::before 已用于 hover 左缘流光，不能复用。
 */
.session-item.group-start {
  margin-top: 14px;
}

.session-item.group-start::after {
  content: '';
  position: absolute;
  left: 0;
  right: 0;
  /* 落在「8px 行距 + 14px 外边距」共 22px 分隔带的正中 */
  top: -11px;
  height: 1px;
  background: linear-gradient(
    90deg,
    transparent,
    rgba(125, 145, 185, 0.45),
    transparent
  );
  pointer-events: none;
}

.session-main {
  display: flex;
  align-items: flex-start;
  gap: 8px;
  min-width: 0;
  flex: 1;
}

.session-icon {
  flex: none;
  margin-top: 2px;
  color: var(--app-muted);
}

.session-pin {
  flex: none;
  color: var(--app-accent-2);
  font-size: 12px;
}

.session-item.active .session-icon {
  color: var(--app-accent);
}

.session-text {
  display: flex;
  flex-direction: column;
  gap: 6px;
  min-width: 0;
  flex: 1;
}

/* 第一行：标题 + 状态胶囊（胶囊靠右、不参与标题的省略号计算） */
.session-top {
  display: flex;
  align-items: center;
  gap: 8px;
  min-width: 0;
}

.session-name {
  flex: 1;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  font-size: 12.5px;
  font-weight: 600;
}

.session-top .state-pill {
  flex: none;
  /* 会话栏只有 240px：胶囊收紧一点，把宽度让给标题 */
  padding: 0 6.5px;
  height: 17px;
  font-size: 10.5px;
  line-height: 17px;
  letter-spacing: 0;
}

.session-cluster {
  color: var(--app-accent-2);
}

/* 管理员列表的 owner 标记：只占第二行，不新增行高；长名省略，完整值看 title。 */
.session-owner {
  display: inline-block;
  max-width: 84px;
  overflow: hidden;
  text-overflow: ellipsis;
  vertical-align: bottom;
  color: var(--app-warning);
  font-weight: 600;
}

/* 第二行：集群 · 消息数 · 时间（单行省略，不再换行成竖条） */
.session-meta {
  margin: 0;
  /* 右侧预留悬浮操作的宽度：hover 时文字不跳动 */
  padding-right: 52px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  font-size: 11.5px;
  color: var(--app-faint);
}

.session-tools {
  position: absolute;
  right: 6px;
  bottom: 6px;
  display: none;
  align-items: center;
  gap: 2px;
}

.session-item:hover .session-tools,
.session-item.active .session-tools {
  display: flex;
}

.conversation-list.collapsed .list-head {
  flex-direction: column;
  justify-content: center;
  gap: 6px;
  padding: 8px 0;
}

.ctx-toggle {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 26px;
  height: 26px;
  flex: none;
  border: none;
  border-radius: 6px;
  background: transparent;
  color: var(--app-muted);
  cursor: pointer;
  font-size: 13px;
  transition:
    color 0.15s ease,
    background 0.15s ease;
}

.ctx-toggle:hover {
  color: var(--app-text);
  background: var(--app-surface-2);
}
.session-group { font-size: 14px; font-weight: 500; margin: 8px; }
</style>
