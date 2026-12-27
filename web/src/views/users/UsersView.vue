<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue'
import { ElMessage, ElMessageBox } from 'element-plus'
import {
  Delete,
  Edit,
  Lock,
  Plus,
  Refresh,
  Unlock,
  User,
} from '@element-plus/icons-vue'

import { listClusters, delegationNamespaces } from '@/api/clusters'
import EnterpriseLoginPanel from './EnterpriseLoginPanel.vue'
import TechEmptyState from '@/components/TechEmptyState.vue'
import {
  createGrant,
  createUser,
  deleteGrant,
  deleteUser,
  describeUsersError,
  listGrants,
  listClusterRoleBindings,
  type ClusterRoleBinding,
  type DelegationPolicy,
  listRoles,
  listUsers,
  searchUsers,
  updateGrant,
  updateUser,
} from '@/api/users'
import type {
  AuthRole,
  AuthUser,
  AuthzGrant,
  CreateGrantRequest,
  CreateUserRequest,
  GrantPermission,
  GrantPrincipalType,
  UpdateUserRequest,
} from '@/api/types'
import { useAuthStore } from '@/stores/auth'
import { hasPermission, PERM, permissionsOf } from '@/utils/permission'

const registered = ref<Awaited<ReturnType<typeof listClusters>>>([])
const auth = useAuthStore()
const initialQuery = new URLSearchParams(window.location.search).get('q') || ''

type SectionKey = 'users' | 'roles' | 'grants' | 'enterprise'
const SECTION_META: Array<{ key: SectionKey; title: string; desc: string }> = [
  { key: 'users', title: '用户管理', desc: '账号、角色与状态' },
  { key: 'roles', title: '角色与权限', desc: '三种角色及其授权范围' },
  { key: 'grants', title: '授权委派', desc: 'namespace 授权与销毁委派' },
  { key: 'enterprise', title: '企业登录', desc: 'OIDC 单点登录与准入' },
]
const activeSection = ref<SectionKey>('users')

/** P3.11 后端全部用户/权限端点要求 user.manage，前端只隐藏无权入口。 */
const canManage = computed(() => hasPermission(permissionsOf(auth.role), PERM.userManage))

const users = ref<AuthUser[]>([])
const roles = ref<AuthRole[]>([])
const grants = ref<AuthzGrant[]>([])
const loading = ref(false)
const ROLE_ORDER: Record<string, number> = { user: 0, admin: 2 }

function normalizedRoles(list: AuthRole[]): AuthRole[] {
  return list
    .filter((role) => ROLE_ORDER[role.name] !== undefined)
    .map((role) => ({
      ...role,
      permissions: Array.isArray(role.permissions) ? role.permissions : [],
    }))
    .sort((a, b) => ROLE_ORDER[a.name]! - ROLE_ORDER[b.name]!)
}

function defaultUserRoleID(): string {
  return roles.value.find((role) => role.name === 'user')?.id ?? ''
}

const currentUserId = computed(() => auth.user?.userId ?? '')

function formatTime(value?: string): string {
  if (!value) {
    return '—'
  }
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) {
    return value
  }
  return date.toLocaleString()
}

function roleName(id?: string): string {
  return roles.value.find((r) => r.id === id)?.name ?? id ?? '—'
}

function userStatusType(status?: string): 'success' | 'danger' | 'warning' | 'info' {
  switch (status) {
    case 'active':
      return 'success'
    case 'disabled':
      return 'warning'
    default:
      return 'info'
  }
}

function userStatusText(status?: string): string {
  switch (status) {
    case 'active':
      return '正常'
    case 'disabled':
      return '停用'
    default:
      return status || '未知'
  }
}

function principalTypeText(type?: string): string {
  return type === 'group' ? '组' : '用户'
}

/** 账号来源标签：后端只给 local / oidc / local+oidc，未知值原样展示不猜。 */
const SOURCE_LABELS: Record<string, string> = {
  local: '本地',
  oidc: '企业SSO',
  portal: '效能平台',
  'local+oidc': '本地+SSO',
}

function sourceLabel(source?: string): string {
  const key = source || 'local'
  return SOURCE_LABELS[key] ?? key
}

function sourcePillClass(source?: string): string {
  return !source || source === 'local' ? 'mute' : 'sso'
}

const detail = ref<AuthUser>()
function external(u: AuthUser) {
  return u.source === 'oidc' || u.source === 'portal'
}
function primary(u: AuthUser) {
  return external(u) ? u.displayName?.trim() || u.email || u.username : u.username
}
function secondary(u: AuthUser) {
  return [...new Set([!external(u) && u.displayName?.trim(), u.email].filter(v => v && v !== primary(u)))].join(' · ')
}
function userLabel(u: AuthUser) {
  return [primary(u), secondary(u)].filter(Boolean).join(' · ')
}
function memberName(id: string) {
  const u = users.value.find(item => item.id === id)
  return u ? userLabel(u) : '用户已不可用'
}
const namespaces = ref(new Map<string, string[]>())
async function loadNamespaces(id: string) {
  if (namespaces.value.has(id)) return
  const generation = editGeneration
  try {
    const names = await delegationNamespaces(id)
    if (generation === editGeneration) namespaces.value.set(id, names)
  } catch {
    if (generation === editGeneration) ElMessage.warning('无法读取集群命名空间，可手动输入明确名称')
  }
}
function namespaceOptions(id: string) {
  if (namespaces.value.has(id)) return namespaces.value.get(id)
  return [...new Set(grants.value.filter(g => g.clusterId === id).flatMap(g => g.namespaces ?? []).filter(ns => ns !== '*'))]
}
function protectedUser(u: AuthUser) {
  return !!(u.isBuiltin || u.legacyProtected)
}

function grantPermissionText(permission: string): string {
  return permission
}

function escapeNamespaces(list: string[]): string {
  return list.length ? list.join(' / ') : '—'
}

const userSearch = reactive({
  q: initialQuery,
  role: '',
  source: '',
  status: '',
  page: 1,
})
const userPage = ref<AuthUser[]>([])
const userTotal = ref(0)
const userSearchLoading = ref(false)
const userSearchError = ref(false)
let searchGeneration = 0
let searchTimer: ReturnType<typeof setTimeout> | undefined

async function refreshUserPage(): Promise<void> {
  if (searchTimer !== undefined) clearTimeout(searchTimer)
  const generation = ++searchGeneration
  userSearchLoading.value = true
  userSearchError.value = false
  const params = new URLSearchParams({ page: String(userSearch.page), pageSize: '20' })
  if (userSearch.q.trim()) params.set('q', userSearch.q.trim())
  if (userSearch.source) params.set('source', userSearch.source)
  if (userSearch.role) params.set('roles', userSearch.role)
  if (userSearch.status) params.set('status', userSearch.status)
  try {
    const result = await searchUsers(params)
    if (generation !== searchGeneration) return
    userTotal.value = result.total
    userPage.value = result.items
    const lastPage = Math.max(1, Math.ceil(result.total / 20))
    if (userSearch.page > lastPage) userSearch.page = lastPage
  } catch {
    if (generation === searchGeneration) userSearchError.value = true
  } finally {
    if (generation === searchGeneration) userSearchLoading.value = false
  }
}

function queueUserSearch(): void {
  ++searchGeneration
  if (searchTimer !== undefined) clearTimeout(searchTimer)
  userSearchLoading.value = true
  searchTimer = setTimeout(() => void refreshUserPage(), 300)
}

watch(() => [userSearch.q, userSearch.role, userSearch.source, userSearch.status], () => {
  userSearch.page = 1
  queueUserSearch()
})
watch(() => userSearch.page, queueUserSearch)
onBeforeUnmount(() => {
  ++searchGeneration
  if (searchTimer !== undefined) clearTimeout(searchTimer)
})

async function loadAll(): Promise<void> {
  const pageLoad = refreshUserPage()
  loading.value = true
  try {
    const [userList, roleList, grantList] = await Promise.all([listUsers(), listRoles(), listGrants()])
    await pageLoad
    users.value = userList
    roles.value = normalizedRoles(roleList)
    if (!userForm.visible && !roles.value.some((role) => role.id === userForm.roleId)) {
      userForm.roleId = defaultUserRoleID()
    }
    grants.value = grantList

  } catch (error) {
    ElMessage.error(describeUsersError('加载用户与权限', error))
  } finally {
    loading.value = false
  }
}

onMounted(async () => {
  await loadAll()
  try { registered.value = await listClusters() }
  catch { ElMessage.warning('集群列表读取失败，请重新加载页面后配置集群权限') }
})

/** ---------------- 用户管理 ---------------- */

type Draft = DelegationPolicy & { enabled: boolean; expiresAt: string | null }
const selected = ref<string[]>([])
const drafts = ref(new Map<string, Draft>())
const existing = ref<ClusterRoleBinding[]>([])
const revision = ref(0)
const reason = ref('')
const clusterRole = 'cluster_admin'
const originalRole = ref('')
let editGeneration = 0

function draft(id: string): Draft {
  if (!drafts.value.has(id)) {
    const old = existing.value.find(b => b.clusterId === id)
    const policy = old?.delegationPolicy
    drafts.value.set(id, {
      enabled: !!policy, expiresAt: old?.expiresAt ?? null,
      namespaces: [...(policy?.namespaces ?? [])],
      actions: (policy?.actions ?? ['read', 'logs']).filter((action) => String(action) !== 'exec'), maxDays: policy?.maxDays ?? 7,
    })
  }
  return drafts.value.get(id)!
}
const selectedDrafts = computed(() => selected.value.map(id => ({
  id, name: registered.value.find(c => c.id === id)?.name ?? id, policy: draft(id),
})))
const bindingChange = computed(() => {
  const ids = userForm.roleId === clusterRole ? selected.value : []
  const removeBindingIds = existing.value.filter(b => !ids.includes(b.clusterId)).map(b => b.id)
  const upsert: Omit<ClusterRoleBinding, 'id'>[] = []
  for (const clusterId of ids) {
    const d = draft(clusterId)
    const old = existing.value.find(b => b.clusterId === clusterId)
    const delegationPolicy = d.enabled ? { namespaces: d.namespaces, actions: d.actions, maxDays: d.maxDays } : null
    if (old && (old.expiresAt ?? null) === d.expiresAt && JSON.stringify(old.delegationPolicy ?? null) === JSON.stringify(delegationPolicy)) continue
    upsert.push({ clusterId, expiresAt: d.expiresAt || null, delegationPolicy })
  }
  if (removeBindingIds.length + upsert.length === 0) return undefined
  return { expectedRevision: revision.value, removeBindingIds, upsert, reason: reason.value.trim() }
})

const userForm = reactive({
  visible: false,
  mode: 'create' as 'create' | 'edit',
  id: '',
  username: '',
  displayName: '',
  password: '',
  roleId: '',
  status: 'active',
})
const savingUser = ref(false)
const editingBuiltin = computed(() => userForm.mode === 'edit' && users.value.some(
  (user) => user.id === userForm.id && protectedUser(user),
))

function resetUserForm(): void {
  editGeneration++
  namespaces.value.clear()
  drafts.value.clear()
  existing.value = []
  selected.value = []
  reason.value = ''
  revision.value = 0
  originalRole.value = ''
  userForm.visible = false
  userForm.mode = 'create'
  userForm.id = ''
  userForm.username = ''
  userForm.displayName = ''
  userForm.password = ''
  userForm.roleId = defaultUserRoleID()
  userForm.status = 'active'
}

function openCreateUser(): void {
  resetUserForm()
  userForm.visible = true
}

async function openEditUser(target: AuthUser) {
  resetUserForm()
  const generation = editGeneration
  try {
    const bindings = await listClusterRoleBindings(target.id)
    if (generation !== editGeneration) return
    revision.value = bindings.revision
    existing.value = bindings.items.filter(b => !b.expiresAt || Date.parse(b.expiresAt) > Date.now())
    selected.value = existing.value.map(b => b.clusterId)
  } catch (error) {
    ElMessage.error(describeUsersError('读取用户集群范围', error))
    return
  }
  userForm.mode = 'edit'
  userForm.id = target.id
  userForm.username = target.username
  userForm.displayName = target.displayName ?? ''
  userForm.password = ''
  userForm.roleId = roles.value.some((role) => role.id === target.roleId)
    ? (target.roleId ?? defaultUserRoleID())
    : defaultUserRoleID()
  if (selected.value.length) userForm.roleId = clusterRole
  originalRole.value = userForm.roleId
  userForm.status = target.status === 'disabled' ? 'disabled' : 'active'
  userForm.visible = true
}

async function submitUser(): Promise<void> {
  const username = userForm.username.trim()
  if (!username) {
    ElMessage.warning('请输入用户名')
    return
  }
  if (userForm.mode === 'create' && userForm.password.length < 8) {
    ElMessage.warning('密码长度不能少于 8 位')
    return
  }
  if (userForm.mode === 'edit' && userForm.password && userForm.password.length < 8) {
    ElMessage.warning('新密码长度不能少于 8 位')
    return
  }
  if (!userForm.roleId) {
    ElMessage.warning('请选择角色')
    return
  }
  const cluster = userForm.roleId === clusterRole
  const roleId = cluster ? defaultUserRoleID() : userForm.roleId
  if (!roleId) return void ElMessage.warning('未加载到普通用户角色，请刷新后重试')
  if (cluster && !selected.value.length) return void ElMessage.warning('请至少选择一个管理集群')
  if (cluster && selected.value.some(id => !registered.value.some(c => c.id === id)) && bindingChange.value)
    return void ElMessage.warning('集群列表未就绪或目标已变更，请刷新后重试')
  const clusterBindings = roleName(roleId) === 'admin' ? undefined : bindingChange.value
  if (clusterBindings && userForm.status !== 'active') return void ElMessage.warning('调整集群权限时账号须为启用状态')
  if (clusterBindings && !clusterBindings.reason) return void ElMessage.warning('请填写授权变更原因')
  if (clusterBindings?.upsert.some(b => b.delegationPolicy && (!b.delegationPolicy.namespaces.length || !b.delegationPolicy.actions.length)))
    return void ElMessage.warning('请指定可分配的命名空间和操作')
  if (clusterBindings?.upsert.some(b => b.expiresAt && Date.parse(b.expiresAt) <= Date.now()))
    return void ElMessage.warning('请选择未来的到期时间')
  if (savingUser.value) return
  savingUser.value = true
  try {
    const removed = existing.value.filter(b => !cluster || !selected.value.includes(b.clusterId) ||
      clusterBindings?.upsert.some(item => item.clusterId === b.clusterId))
    if (removed.length || (originalRole.value && originalRole.value !== userForm.roleId) || (cluster && userForm.status === 'disabled')) {
      const names = removed.map(b => registered.value.find(c => c.id === b.clusterId)?.name ?? b.clusterId)
      const impact = names.length ? '以下集群的原绑定及其子授权将撤销：' + names.join('、') : '请确认角色或账号状态变更。'
      try {
        await ElMessageBox.confirm(impact + ' 停用或切换平台角色会撤销相关委派，独立资源授权保留。', '确认权限变更')
      } catch { return }
    }
    if (userForm.mode === 'create') {
      const req: CreateUserRequest = {
        username,
        displayName: userForm.displayName.trim() || undefined,
        password: userForm.password,
        roleId, clusterBindings,
        status: userForm.status,
      }
      await createUser(req)
      ElMessage.success(`用户 ${username} 已创建`)
    } else {
      const patch: UpdateUserRequest = {
        displayName: userForm.displayName.trim(),
        roleId, clusterBindings,
        status: userForm.status,
      }
      if (userForm.password) {
        patch.password = userForm.password
      }
      await updateUser(userForm.id, patch)
      ElMessage.success('用户信息已更新')
    }
    resetUserForm()
    await loadAll()
  } catch (error) {
    ElMessage.error(describeUsersError('保存用户', error))
  } finally {
    savingUser.value = false
  }
}

async function toggleUserStatus(target: AuthUser): Promise<void> {
  if (!canManage.value) {
    return
  }
  if (target.id === currentUserId.value && target.status !== 'disabled') {
    ElMessage.warning('不能停用当前登录账号')
    return
  }
  const next = target.status === 'disabled' ? 'active' : 'disabled'
  try {
    if (next === 'disabled') {
      try { await ElMessageBox.confirm('停用将冻结账号并撤销相关委派，重新启用不会恢复已撤销的委派。', '确认停用 ' + primary(target)) }
      catch { return }
    }
    await updateUser(target.id, { status: next })
    ElMessage.success(next === 'active' ? `已启用 ${primary(target)}` : `已停用 ${primary(target)}`)
    await loadAll()
  } catch (error) {
    ElMessage.error(describeUsersError('切换用户状态', error))
  }
}

async function handleDeleteUser(target: AuthUser): Promise<void> {
  if (!canManage.value) {
    return
  }
  try {
    await ElMessageBox.confirm(`确定删除用户「${userLabel(target)}」？该操作不可恢复。`, '删除用户', {
      confirmButtonText: '删除',
      cancelButtonText: '取消',
      type: 'warning',
    })
  } catch {
    return
  }
  try {
    await deleteUser(target.id)
    ElMessage.success('用户已删除')

    await loadAll()
  } catch (error) {
    ElMessage.error(describeUsersError('删除用户', error))
  }
}

/** ---------------- 授权委派 ---------------- */

const grantForm = reactive({
  visible: false,
  mode: 'create' as 'create' | 'edit',
  id: '',
  principalType: 'user' as GrantPrincipalType,scopeType:'namespace',
  principalId: '',
  clusterId: '',
  namespacesText: '',
  permissions: [] as GrantPermission[],
  expiresAt: '',
})
const savingGrant = ref(false)
const grantNamespaces = computed({
  get: () => splitNamespaces(grantForm.namespacesText),
  set: (values: string[]) => { grantForm.namespacesText = values.join(', ') },
})
function changeGrantCluster() {
  grantNamespaces.value = []
}


function resetGrantForm(): void {
  grantForm.visible = false
  grantForm.mode = 'create'
  grantForm.id = ''
  grantForm.principalType = 'user'
  grantForm.principalId = ''
  grantForm.clusterId = ''
  grantForm.namespacesText = ''
  grantForm.scopeType='namespace';grantForm.permissions = ['read','logs']
  grantForm.expiresAt = ''
}

function openCreateGrant(): void {
  grantForm.mode = 'create'
  grantForm.id = ''
  grantForm.principalType = 'user'
  grantForm.principalId = ''
  grantForm.clusterId = ''
  grantForm.namespacesText = ''
  grantForm.scopeType='namespace';grantForm.permissions = ['read','logs']
  grantForm.expiresAt = ''
  grantForm.visible = true
}

function openEditGrant(target: AuthzGrant): void {
  grantForm.mode = 'edit'
  grantForm.id = target.id
  grantForm.principalType = target.principalType
  grantForm.principalId = target.principalId
  grantForm.clusterId = target.clusterId ?? ''
  grantForm.namespacesText = (target.namespaces ?? []).join(', ')
  grantForm.scopeType=target.scopeType??'namespace';grantForm.permissions = (target.actions ?? target.permissions).filter((action) => String(action) !== 'exec')
  grantForm.expiresAt = target.expiresAt??''
  grantForm.visible = true
}

function splitNamespaces(text: string): string[] {
  return text
    .split(/[,，;；\s]+/)
    .map((part) => part.trim())
    .filter(Boolean)
}

async function submitGrant(): Promise<void> {
  const principalId = grantForm.principalId.trim()
  if (!principalId) {
    ElMessage.warning('请选择用户')
    return
  }
  const namespaces = splitNamespaces(grantForm.namespacesText)
  if (grantForm.scopeType==='namespace' && namespaces.length === 0) {
    ElMessage.warning('至少授权一个 namespace')
    return
  }
  if (grantForm.permissions.length === 0) {
    ElMessage.warning('至少选择一项权限')
    return
  }
  savingGrant.value = true
  try {
    const req:CreateGrantRequest={userId:principalId,clusterId:grantForm.clusterId,scopeType:grantForm.scopeType,namespaces:grantForm.scopeType==='cluster'?[]:namespaces,actions:grantForm.permissions,expiresAt:grantForm.expiresAt||null}
    if(grantForm.mode==='create')await createGrant(req);else await updateGrant(grantForm.id,req)
    ElMessage.success('授权已保存')
    resetGrantForm()
    await loadAll()
  } catch (error) {
    ElMessage.error(describeUsersError('保存授权委派', error))
  } finally {
    savingGrant.value = false
  }
}

async function handleRevokeGrant(target: AuthzGrant): Promise<void> {
  if (!canManage.value) {
    return
  }
  try {
    await ElMessageBox.confirm(
      `确定撤销对「${memberName(target.principalId)}」的授权委派？立即生效，集群侧 RBAC 回收在 P4.6 落地。`,
      '撤销授权委派',
      {
        confirmButtonText: '撤销',
        cancelButtonText: '取消',
        type: 'warning',
      },
    )
  } catch {
    return
  }
  try {
    await deleteGrant(target.id)
    ElMessage.success('授权委派已撤销')
    await loadAll()
  } catch (error) {
    ElMessage.error(describeUsersError('撤销授权委派', error))
  }
}

</script>

<template>
  <section class="users-page">
    <div class="page-head">
      <h2 class="title">
        <el-icon class="title-icon"><User /></el-icon>
        用户与权限
      </h2>
      <span class="desc">账号、角色权限矩阵、集群资源授权与企业登录。</span>
      <el-button text class="refresh" :icon="Refresh" :loading="loading" @click="loadAll">刷新</el-button>
    </div>

    <TechEmptyState
      v-if="!canManage"
      title="无平台管理权限"
      hint="需要 user.manage 权限才能管理用户与授权；当前角色仅可查看本页入口。"
    />
    <template v-else>
      <div class="stat-grid">
        <div class="card stat">
          <div class="l">用户总数</div>
          <div class="v mono">{{ users.length }}</div>
        </div>
        <div class="card stat">
          <div class="l">已停用</div>
          <div class="v mono mute">{{ users.filter((u) => u.status === 'disabled').length }}</div>
        </div>
        <div class="card stat">
          <div class="l">授权委派</div>
          <div class="v mono">{{ grants.length }}</div>
        </div>

      </div>

      <div class="users-layout">
        <aside class="users-rail" aria-label="用户与权限分区">
          <button
            v-for="meta in SECTION_META"
            :key="meta.key"
            type="button"
            class="rail-item"
            :class="{ active: activeSection === meta.key }"
            :aria-label="meta.title"
            @click="activeSection = meta.key"
          >
            <span class="rail-title">{{ meta.title }}</span>
            <span class="rail-desc">{{ meta.desc }}</span>
          </button>
        </aside>

        <div class="users-content">
          <!-- 用户列表 -->
          <div v-if="activeSection === 'users'" class="card panel">
            <div class="row panel-head">
              <div class="grow">
                <div class="sub strong">账号列表</div>
                <div class="muted small">点击姓名或账号查看身份详情。</div>
              </div>
              <el-button type="primary" :icon="Plus" @click="openCreateUser">创建用户</el-button>
            </div>
            <div class="account-filters">
              <el-input v-model="userSearch.q" clearable maxlength="128" aria-label="搜索用户名、姓名、邮箱或角色"
                placeholder="搜索用户名、姓名、邮箱或角色" @keyup.enter="refreshUserPage" />
              <el-select v-model="userSearch.role" clearable aria-label="按角色筛选" placeholder="全部角色">
                <el-option label="平台管理员" value="admin" />
                <el-option label="集群管理员" value="cluster_admin" />
                <el-option label="普通用户" value="user" />
              </el-select>
              <el-select v-model="userSearch.source" clearable aria-label="按登录来源筛选" placeholder="全部来源">
                <el-option v-for="(label, source) in SOURCE_LABELS" :key="source" :value="source" :label="label" />
              </el-select>
              <el-select v-model="userSearch.status" clearable aria-label="按状态筛选" placeholder="全部状态">
                <el-option label="启用" value="active" />
                <el-option label="停用" value="disabled" />
              </el-select>
            </div>
            <div v-if="userSearchLoading" class="muted center-hint">加载中…</div>
            <div v-else-if="userSearchError" class="muted center-hint">
              用户查询失败 <el-button text @click="refreshUserPage">重试</el-button>
            </div>
            <div v-else-if="userPage.length === 0" class="muted center-hint">没有符合条件的用户。</div>
            <div v-else class="list">
              <div v-for="target in userPage" :key="target.id" class="row list-item">
                <div class="grow identity">
                  <div class="row top">
                    <button class="account-title" @click="detail = target">{{ primary(target) }}</button>
                    <span class="pill role">{{ target.displayRole === "cluster_admin" ? "集群管理员" : roleName(target.roleId) === "admin" ? "平台管理员" : "普通用户" }}</span>
                    <span v-if="target.legacyProtected" class="pill">升级保护 · 待确认</span>
                    <span v-if="target.isBuiltin" class="pill">内置账号</span>
                    <span class="pill" :class="userStatusType(target.status)">{{ userStatusText(target.status) }}</span>
                    <span class="pill" :class="sourcePillClass(target.source)">{{ sourceLabel(target.source) }}</span>
                  </div>
                  <div class="muted meta">
                    <span>{{ secondary(target) }}</span>
                    <span v-if="target.managedClusters?.length">管理 {{ target.managedClusters.length }} 个集群 · {{ target.managedClusters.join('、') }}</span>
                  </div>
                </div>
                <span class="faint small mono">创建于 {{ formatTime(target.createdAt) }}</span>
                <el-button size="small" text :icon="Edit" @click="openEditUser(target)">编辑</el-button>
                <el-button
                  v-if="target.id !== currentUserId && !protectedUser(target)"
                  size="small"
                  text
                  :icon="target.status === 'disabled' ? Unlock : Lock"
                  @click="toggleUserStatus(target)"
                >
                  {{ target.status === 'disabled' ? '启用' : '停用' }}
                </el-button>
                <el-button
                  v-if="target.id !== currentUserId && !protectedUser(target)"
                  size="small"
                  text
                  type="danger"
                  :icon="Delete"
                  @click="handleDeleteUser(target)"
                >
                  删除
                </el-button>
              </div>
            </div>
            <el-pagination v-if="!userSearchError && userTotal > 0"
              v-model:current-page="userSearch.page" :total="userTotal" :page-size="20" layout="total, prev, pager, next" />
          </div>

          <!-- 角色权限矩阵 -->
          <div v-if="activeSection === 'roles'" class="card panel">
            <div class="row panel-head">
              <div class="grow">
                <div class="sub strong">角色与权限矩阵</div>
                <div class="muted small">平台角色负责全局功能，集群管理员通过指定集群的绑定获得运维权限。</div>
              </div>
            </div>
            <div v-if="loading" class="muted center-hint">加载中…</div>
            <div v-else class="role-list">
              <div class="role-card">
                <div class="row role-head">
                  <span class="t">平台管理员</span>
                  <span class="pill role">admin</span>
                </div>
                <p class="muted small role-desc">管理平台配置、用户、授权和已接入的集群。</p>
                <div class="perm-list">
                  <span class="pill perm wildcard">平台功能全量权限 *</span>
                </div>
              </div>
              <div class="role-card">
                <div class="row role-head">
                  <span class="t">集群管理员</span>
                  <span class="pill role">cluster_admin</span>
                </div>
                <p class="muted small role-desc">管理指定集群的集群级资源和全部命名空间，包括后续新增的命名空间。销毁权限需单独授权。</p>
                <div class="perm-list">
                  <span class="pill perm">按集群绑定</span>
                  <span class="pill perm">受限委派需单独启用</span>
                </div>
                <el-button text @click="activeSection = 'users'">前往用户列表分配</el-button>
                <p class="muted small">创建或编辑用户时选择「集群管理员」，再选择负责的集群。</p>
              </div>
              <div class="role-card">
                <div class="row role-head">
                  <span class="t">普通用户</span>
                  <span class="pill role">user</span>
                </div>
                <p class="muted small role-desc">在已授权的集群和资源范围内发起集群对话、巡检或执行操作。</p>
                <div class="perm-list">
                  <span v-for="permission in roles.find(role => role.name === 'user')?.permissions ?? []"
                    :key="permission" class="pill perm">{{ permission }}</span>
                </div>
              </div>
            </div>
          </div>

          <!-- 授权委派 -->
          <div v-if="activeSection === 'grants'" class="card panel">
            <div class="row panel-head">
              <div class="grow">
                <div class="sub strong">授权委派</div>
                <div class="muted small">按用户/组授予 namespace 权限；destroy 为销毁委派（带有效期）。</div>
              </div>
              <el-button type="primary" :icon="Plus" @click="openCreateGrant">新建委派</el-button>
            </div>
            <div v-if="loading" class="muted center-hint">加载中…</div>
            <div v-else-if="grants.length === 0" class="muted center-hint">暂无授权委派。</div>
            <div v-else class="list">
              <div v-for="grant in grants" :key="grant.id" class="row list-item">
                <div class="grow identity">
                  <div class="row top">
                    <span class="t">{{ principalTypeText(grant.principalType) }}</span>
                    <span class="t mono">{{
                      grant.principalType === 'group' ? `@${grant.principalId}` : memberName(grant.principalId)
                    }}</span>
                    <span
                      v-for="permission in grant.permissions"
                      :key="permission"
                      class="pill"
                      :class="permission === 'destroy' ? 'danger' : 'ok'"
                    >
                      {{ grantPermissionText(permission) }}
                    </span>
                  </div>
                  <div class="muted meta">
                    <span>namespace</span>
                    <span class="mono">{{ escapeNamespaces(grant.namespaces ?? []) }}</span>
                    <span v-if="grant.clusterId" class="faint">· {{ grant.clusterId }}</span>
                  </div>
                </div>
                <div class="meta expiry">
                  <span v-if="grant.expiresAt" class="faint small mono">至 {{ formatTime(grant.expiresAt) }}</span>
                  <span v-else class="pill mute">长期有效</span>
                </div>
                <el-button size="small" text :icon="Edit" @click="openEditGrant(grant)">编辑</el-button>
                <el-button size="small" text type="danger" :icon="Delete" @click="handleRevokeGrant(grant)">
                  撤销
                </el-button>
              </div>
            </div>
          </div>

          <!-- API Token -->
          <EnterpriseLoginPanel v-if="activeSection === 'enterprise'" />
        </div>
      </div>
    </template>

    <!-- 创建 / 编辑用户 -->
    <el-dialog :model-value="!!detail" title="用户详情" width="min(480px, 95vw)" @close="detail = undefined">
      <el-descriptions v-if="detail" :column="1" border>
        <el-descriptions-item label="用户名">{{ detail.username }}</el-descriptions-item>
        <el-descriptions-item label="显示名">{{ detail.displayName || '—' }}</el-descriptions-item>
        <el-descriptions-item label="邮箱">{{ detail.email || '—' }}</el-descriptions-item>
        <el-descriptions-item label="登录来源">{{ sourceLabel(detail.source) }}</el-descriptions-item>
        <el-descriptions-item label="内部 ID">{{ detail.id }}</el-descriptions-item>
      </el-descriptions>
      <p v-if="detail?.legacyProtected">升级保护已启用。请核实初始化记录后，通过 AEGISOPS_BUILTIN_ADMIN_ID 确认内置账号。</p>
    </el-dialog>
    <el-dialog
      :close-on-press-escape="!savingUser" :show-close="!savingUser"
      :model-value="userForm.visible"
      :title="userForm.mode === 'create' ? '创建用户' : '编辑用户'"
      width="min(560px, 95vw)"
      :close-on-click-modal="false"
      @update:model-value="(value: boolean) => !value && resetUserForm()"
      @closed="resetUserForm"
    >
      <el-form label-position="top" :disabled="savingUser" @submit.prevent="submitUser">
        <el-form-item v-if="userForm.mode === 'create' || !users.some(u => u.id === userForm.id && external(u))" label="用户名">
          <el-input v-model="userForm.username" :disabled="userForm.mode === 'edit'" placeholder="登录账号" />
        </el-form-item>
        <el-form-item label="显示名">
          <el-input v-model="userForm.displayName" placeholder="姓名或备注（可选）" />
        </el-form-item>
        <el-form-item v-if="!editingBuiltin" :label="userForm.mode === 'create' ? '初始密码' : '重置密码（可选）'">
          <el-input
            v-model="userForm.password"
            type="password"
            show-password
            :placeholder="userForm.mode === 'create' ? '至少 8 位' : '留空则保持原密码'"
          />
        </el-form-item>
        <el-form-item label="角色">
          <el-select v-model="userForm.roleId" :disabled="editingBuiltin || userForm.id === currentUserId" class="w-full" placeholder="选择角色">
            <el-option v-for="role in roles" :key="role.id" :label="role.name === 'admin' ? '平台管理员' : '普通用户'" :value="role.id" />
            <el-option label="集群管理员" :value="clusterRole" />
          </el-select>
        </el-form-item>
        <template v-if="userForm.roleId === clusterRole">
          <el-form-item label="管理集群" required>
            <el-select v-model="selected" multiple filterable placeholder="选择一个或多个集群">
              <el-option v-for="c in registered" :key="c.id" :value="c.id" :label="c.name" />
            </el-select>
            <p class="hint">本人可管理所选集群的集群级资源及全部命名空间。销毁权限须单独授权。</p>
          </el-form-item>
          <section v-for="{id, name, policy} in selectedDrafts" :key="id" class="scope-editor">
            <strong>{{ name }}</strong>
            <el-date-picker v-model="policy.expiresAt" type="datetime" placeholder="长期有效（可设置到期时间）" :value-format="'YYYY-MM-DDTHH:mm:ssZ'" />
            <details :open="policy.enabled">
              <summary>高级设置 · {{ policy.enabled ? '已允许向其他用户分配权限' : '仅本人管理' }}</summary>
              <el-checkbox v-model="policy.enabled">允许向其他用户分配权限</el-checkbox>
              <template v-if="policy.enabled">
                <p>以下范围仅限制可分配给他人的权限，不影响本人管理范围。读取包含 Secret 读取资格。</p>
                <el-form-item label="可分配的命名空间">
                  <el-select v-model="policy.namespaces" @visible-change="(open: boolean) => open && loadNamespaces(id)" multiple filterable allow-create default-first-option placeholder="输入命名空间名称后回车">
                    <el-option v-for="ns in namespaceOptions(id)" :key="ns" :value="ns" :label="ns" />
                  </el-select>
                </el-form-item>
                <el-checkbox-group v-model="policy.actions">
                  <el-checkbox value="read" :disabled="policy.actions.length > 1">读取</el-checkbox>
                  <el-checkbox value="logs" :disabled="!policy.actions.includes('read')">日志</el-checkbox>
                  <el-checkbox value="operate" :disabled="!policy.actions.includes('read')">创建与运维</el-checkbox>
                </el-checkbox-group>
                <p v-if="policy.actions.includes('operate')" class="hint">创建与运维包含在授权范围内申请执行容器命令的能力。每次执行均须真人审批。命令可能读取挂载凭据、修改文件或访问其他服务，Kubernetes RBAC 无法约束容器内的具体行为。</p>
                <el-form-item label="子授权最长有效期（天）"><el-input-number v-model="policy.maxDays" :min="1" :max="365" /></el-form-item>
              </template>
            </details>
          </section>
        </template>
        <el-form-item v-if="bindingChange && roleName(userForm.roleId) !== 'admin'" label="授权变更原因" required>
          <el-input v-model="reason" placeholder="填写授权变更原因" maxlength="512" />
        </el-form-item>
        <el-form-item label="状态">
          <el-switch
            v-model="userForm.status"
            :disabled="editingBuiltin || userForm.id === currentUserId"
            active-value="active"
            inactive-value="disabled"
            active-text="启用"
            inactive-text="停用"
          />
        </el-form-item>
        <p v-if="userForm.mode === 'edit' && userForm.id === currentUserId" class="hint small">
          不能停用或变更当前登录账号的角色（后端同样强校验）。
        </p>
        <div class="row dialog-actions">
          <el-button :disabled="savingUser" @click="resetUserForm">取消</el-button>
          <el-button type="primary" :loading="savingUser" :disabled="savingUser" @click="submitUser">
            保存
          </el-button>
        </div>
      </el-form>
    </el-dialog>

    <!-- 创建 / 编辑授权委派 -->
    <el-dialog
      :model-value="grantForm.visible"
      :title="grantForm.mode === 'create' ? '新建授权委派' : '编辑授权委派'"
      width="480px"
      :close-on-click-modal="false"
      @closed="resetGrantForm"
    >
      <el-form label-position="top" @submit.prevent="submitGrant">
        <el-form-item label="用户"><el-select v-model="grantForm.principalId" filterable :disabled="grantForm.mode==='edit'"><el-option v-for="u in users.filter(u=>u.status==='active' && roleName(u.roleId)!=='admin')" :key="u.id" :value="u.id" :label="userLabel(u)"/></el-select></el-form-item>
        <el-form-item label="集群"><el-select v-model="grantForm.clusterId" @change="changeGrantCluster" :disabled="grantForm.mode==='edit'"><el-option v-for="c in registered" :key="c.id" :value="c.id" :label="c.name"/></el-select></el-form-item>
        <el-form-item label="资源范围"><el-select v-model="grantForm.scopeType" @change="grantForm.permissions=['read']"><el-option label="命名空间内的资源" value="namespace"/><el-option label="集群级对象（不含命名空间内的资源）" value="cluster"/></el-select></el-form-item>
        <el-form-item v-if="grantForm.scopeType==='namespace'" label="命名空间"><el-select v-model="grantNamespaces" multiple filterable allow-create default-first-option
          :disabled="!grantForm.clusterId" placeholder="选择或输入命名空间"
          @visible-change="(open: boolean) => open && loadNamespaces(grantForm.clusterId)">
          <el-option label="全部命名空间（包含未来新增）" value="*" />
          <el-option v-for="ns in namespaceOptions(grantForm.clusterId)" :key="ns" :value="ns" :label="ns" />
        </el-select></el-form-item>
        <el-form-item label="常用授权"><el-button v-for="(label,n) in ['只读诊断','普通变更','允许删除']" :key="label" @click="grantForm.permissions=['read',...(grantForm.scopeType==='namespace'?['logs']:[]),...(['operate','destroy'].slice(0,n))]">{{label}}</el-button></el-form-item>
        <p v-if="grantForm.scopeType === 'namespace'" class="form-hint">namespace 的 read 授权包含 Secret 读取资格；Agent 每次读取仍须用户确认。</p>
        <el-form-item label="允许的动作"><el-select v-model="grantForm.permissions" multiple><el-option v-for="a in (grantForm.scopeType==='cluster'?['read','operate','destroy','shell']:['read','logs','operate','destroy','secret.read'])" :key="a" :value="a" :label="a === 'operate' ? '创建与运维' : a"/></el-select></el-form-item>
        <p v-if="grantForm.permissions.includes('operate')" class="form-hint">创建与运维包含在授权范围内申请执行容器命令的能力。每次执行均须真人审批。命令可能读取挂载凭据、修改文件或访问其他服务，Kubernetes RBAC 无法约束容器内的具体行为。</p>
        <el-form-item label="有效期至（可选）">
          <el-date-picker
            v-model="grantForm.expiresAt"
            type="datetime"
            value-format="YYYY-MM-DDTHH:mm:ssZ"
            placeholder="不填则长期有效"
            class="w-full"
          />
        </el-form-item>
        <div class="row dialog-actions">
          <el-button @click="resetGrantForm">取消</el-button>
          <el-button type="primary" :loading="savingGrant" :disabled="savingGrant" @click="submitGrant">
            保存
          </el-button>
        </div>
      </el-form>
    </el-dialog>

  </section>
</template>

<style scoped>
.users-page {
  display: flex;
  flex-direction: column;
  gap: 14px;
  flex: 1;
  width: 100%;
  min-width: 0;
  min-height: 0;
}

.page-head {
  display: flex;
  align-items: center;
  gap: 12px;
  background: var(--app-surface);
  border: 1px solid var(--app-border);
  border-radius: var(--app-radius);
  padding: 14px 16px;
}

.page-head .title {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  margin: 0;
  font-size: 16px;
}

.title-icon {
  color: var(--app-accent-2);
}

.page-head .desc {
  font-size: 12.5px;
  color: var(--app-muted);
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.refresh {
  margin-left: auto;
}

.stat-grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(160px, 1fr));
  gap: 12px;
}

.card {
  background: var(--app-surface);
  border: 1px solid var(--app-border);
  border-radius: var(--app-radius);
}

.stat {
  display: flex;
  flex-direction: column;
  gap: 6px;
  padding: 14px 16px;
  min-width: 0;
}

.stat .l {
  font-size: 12px;
  color: var(--app-muted);
}

.stat .v {
  font-size: 22px;
  font-weight: 650;
}

.stat .v.mute {
  color: var(--app-muted);
}

.users-layout {
  display: flex;
  gap: 14px;
  flex: 1;
  width: 100%;
  min-width: 0;
  min-height: 0;
  align-items: stretch;
}

.users-rail {
  display: flex;
  flex-direction: column;
  gap: 6px;
  flex: none;
  width: 200px;
  min-width: 0;
  min-height: 0;
  overflow-y: auto;
  padding: 8px;
  background: var(--app-surface);
  border: 1px solid var(--app-border);
  border-radius: var(--app-radius);
}

.rail-item {
  display: flex;
  flex-direction: column;
  gap: 2px;
  align-items: flex-start;
  width: 100%;
  padding: 9px 10px;
  border: 1px solid transparent;
  border-radius: 8px;
  background: transparent;
  color: var(--app-sidebar-text);
  text-align: left;
  cursor: pointer;
  transition:
    background 0.15s ease,
    border-color 0.15s ease;
}

.rail-item:hover {
  background: var(--app-surface-hover);
}

.rail-item.active {
  background: var(--app-surface-2);
  border-color: var(--app-hairline);
}

.rail-title {
  font-size: 13px;
  font-weight: 650;
  line-height: 1.4;
}

.rail-item.active .rail-title {
  color: var(--app-accent);
}

.rail-desc {
  font-size: 11.5px;
  line-height: 1.4;
  color: var(--app-muted);
  overflow: hidden;
  display: -webkit-box;
  -webkit-line-clamp: 2;
  -webkit-box-orient: vertical;
}

.users-content {
  flex: 1;
  width: 100%;
  min-width: 0;
  min-height: 0;
  overflow-y: auto;
  overscroll-behavior: contain;
  scrollbar-gutter: stable;
  display: flex;
  flex-direction: column;
}

.panel {
  flex: none;
  width: 100%;
  padding: 16px;
  min-width: 0;
}

.row {
  display: flex;
  align-items: center;
  gap: 8px;
  min-width: 0;
}

.panel-head {
  width: 100%;
  padding-bottom: 12px;
  margin-bottom: 10px;
  border-bottom: 1px solid var(--app-hairline);
}

.grow {
  min-width: 0;
  flex: 1;
}

.sub {
  font-size: 14px;
}

.strong {
  font-weight: 650;
}

.pill {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  flex: none;
  padding: 2px 8px;
  font-size: 11px;
  line-height: 1.4;
  border-radius: 999px;
  background: rgba(99, 102, 241, 0.12);
  color: var(--app-accent);
}

.pill.ok {
  background: rgba(52, 211, 153, 0.12);
  color: #34d399;
}

.pill.danger {
  background: rgba(248, 113, 113, 0.12);
  color: #f87171;
}

.pill.mute {
  background: var(--app-surface-hover);
  color: var(--app-muted);
}

.pill.sso {
  background: rgba(251, 191, 36, 0.14);
  color: #fbbf24;
}

.list {
  display: flex;
  flex-direction: column;
  gap: 10px;
}

.list-item {
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 12px;
  border: 1px solid var(--app-hairline);
  border-radius: 8px;
  background: var(--app-surface-2);
  width: 100%;
  box-sizing: border-box;
}

.identity {
  display: flex;
  flex-direction: column;
  gap: 4px;
}

.top {
  flex-wrap: wrap;
}

.t {
  font-size: 14px;
  font-weight: 650;
}

.meta {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
  font-size: 11.5px;
}

.expiry {
  flex: none;
}

.mono {
  font-family: var(--app-mono, ui-monospace, SFMono-Regular, Menlo, monospace);
}

.faint {
  color: var(--app-faint, var(--app-muted));
  opacity: 0.8;
}

.muted {
  color: var(--app-muted);
}

.center-hint {
  padding: 24px 8px;
  text-align: center;
  font-size: 12.5px;
  color: var(--app-muted);
}

.small {
  font-size: 12px;
}

.role-list {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(220px, 1fr));
  gap: 12px;
}

.role-card {
  padding: 14px;
  border: 1px solid var(--app-hairline);
  border-radius: 8px;
  background: var(--app-surface-2);
  min-width: 0;
}

.role-head {
  margin-bottom: 6px;
}

.role-desc {
  margin: 0 0 10px;
  line-height: 1.5;
}

.perm-list {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
}

.pill.role {
  background: rgba(34, 211, 238, 0.12);
  color: #22d3ee;
}

.pill.perm {
  background: var(--app-surface-hover);
  color: var(--app-strong);
  font-family: var(--app-mono, ui-monospace, SFMono-Regular, Menlo, monospace);
}

.pill.perm.wildcard {
  background: rgba(99, 102, 241, 0.14);
  color: var(--app-accent);
}

.user-select {
  width: 180px;
  flex: none;
}

.w-full {
  width: 100%;
}

.hint {
  margin: 0 0 10px;
  color: var(--app-muted);
  line-height: 1.5;
}

.dialog-actions {
  justify-content: flex-end;
  width: 100%;
  margin-top: 4px;
}

.token-box {
  width: 100%;
  box-sizing: border-box;
  padding: 12px;
  margin-bottom: 12px;
  border: 1px solid var(--app-hairline);
  border-radius: 8px;
  background: var(--app-surface-2);
  overflow-x: auto;
  user-select: all;
}

.token-box .mono {
  font-size: 12px;
  color: var(--app-strong);
  word-break: break-all;
}

@media (max-width: 900px) {
  .users-page {
    flex: none;
  }
  .page-head {
    align-items: flex-start;
    flex-wrap: wrap;
  }
  .page-head .title {
    white-space: nowrap;
  }
  .page-head .desc {
    order: 3;
    flex: 1 0 100%;
    white-space: normal;
  }
  .users-layout {
    flex-direction: column;
  }
  .users-rail {
    flex-direction: row;
    flex-wrap: wrap;
    width: 100%;
    overflow: visible;
  }
  .rail-item {
    width: auto;
    min-width: 120px;
  }
  .users-content {
    overflow: visible;
    scrollbar-gutter: auto;
  }
  .list-item {
    flex-wrap: wrap;
  }
}
.account-filters { display:grid; grid-template-columns: minmax(240px, 2fr) repeat(3, minmax(110px, 1fr)); gap: 10px; margin-bottom: 14px; }
@media (max-width: 1050px) { .account-filters { grid-template-columns: repeat(2,minmax(0, 1fr)); } }
.account-title { color: inherit; background: none; font: inherit; font-weight: 600; border: 0; padding: 0; cursor: pointer; overflow-wrap: anywhere; }
.account-title:hover { text-decoration: underline; }
.scope-editor { display: grid; gap: 10px; padding: 14px; margin-bottom: 16px; border: 1px solid var(--el-border-color); border-radius: 8px; }
.scope-editor summary { cursor: pointer; color: var(--el-color-primary); }
.scope-editor p { font-size: 13px; line-height: 1.6; }
</style>
