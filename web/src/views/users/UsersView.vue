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

import { listClusters } from '@/api/clusters'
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
  saveClusterRoleBindings,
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

const registered=ref<Awaited<ReturnType<typeof listClusters>>>([])
const auth = useAuthStore()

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
  return roles.value.find((role) => role.name === 'user')?.id ?? roles.value[0]?.id ?? ''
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
  'local+oidc': '本地+SSO',
}

function sourceLabel(source?: string): string {
  const key = source || 'local'
  return SOURCE_LABELS[key] ?? key
}

function sourcePillClass(source?: string): string {
  return !source || source === 'local' ? 'mute' : 'sso'
}

/** 下拉/列表里优先给姓名，再带上登录账号，避免只剩一串 oidc 随机串。 */
function userLabel(user: AuthUser): string {
  const name = user.displayName?.trim()
  return name && name !== user.username ? `${name}（${user.username}）` : user.username
}

function grantPermissionText(permission: string): string {
  return permission
}

function escapeNamespaces(list: string[]): string {
  return list.length ? list.join(' / ') : '—'
}

const userSearch = reactive({ q: '', role: '', status: '', page: 1 })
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

watch(() => [userSearch.q, userSearch.role, userSearch.status], () => {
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
    if (!roles.value.some((role) => role.id === userForm.roleId)) {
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
  try{registered.value=await listClusters()}catch{registered.value=[]}
})

/** ---------------- 用户管理 ---------------- */

const bindingDialog = reactive({
  visible: false,
  saving: false,
  userId: '',
  username: '',
  revision: 0,
  reason: '',
  clusters: [] as Array<{ id: string; name: string }>,
  existing: [] as ClusterRoleBinding[],
  selected: [] as string[],
  policyCluster: '',
  policyEnabled: false,
  policyNamespaces: '',
  policyActions: ['read', 'logs'],
  policyDays: 7,
})

async function openBindings(target: AuthUser): Promise<void> {
  try {
    const [bindings, clusters] = await Promise.all([listClusterRoleBindings(target.id), listClusters()])
    Object.assign(bindingDialog, {
      visible: true, userId: target.id, username: target.username,
      revision: bindings.revision, reason: '', clusters, existing: bindings.items,
      selected: bindings.items.map((binding) => binding.clusterId), policyCluster: "",
    })
  } catch (error) {
    ElMessage.error(describeUsersError("集群管理员绑定", error))
  }
}

function selectPolicyCluster(clusterId: string): void {
  const policy = bindingDialog.existing.find((item) => item.clusterId === clusterId)?.delegationPolicy
  bindingDialog.policyEnabled = !!policy
  bindingDialog.policyNamespaces = policy?.namespaces.join(', ') ?? ''
  bindingDialog.policyActions = [...(policy?.actions ?? ['read', 'logs'])]
  bindingDialog.policyDays = policy?.maxDays ?? 7
}

async function submitBindings(): Promise<void> {
  if (bindingDialog.saving) return
  if (!bindingDialog.reason.trim()) { ElMessage.warning('请输入授权变更原因'); return }
  const selected = new Set(bindingDialog.selected)
  const existing = new Set(bindingDialog.existing.map((binding) => binding.clusterId))
  const upsert: Array<{ clusterId: string; expiresAt: string | null; delegationPolicy?: DelegationPolicy | null }> =
    bindingDialog.selected.filter((id) => !existing.has(id)).map((clusterId) => ({ clusterId, expiresAt: null }))
  const policyCluster = bindingDialog.policyCluster
  if (policyCluster && selected.has(policyCluster)) {
    const previous = bindingDialog.existing.find((item) => item.clusterId === policyCluster)
    const policy = bindingDialog.policyEnabled ? {
      namespaces: bindingDialog.policyNamespaces.split(/[,，\s]+/).filter(Boolean),
      actions: bindingDialog.policyActions,
      maxDays: bindingDialog.policyDays,
    } : null
    if (policy && (!policy.namespaces.length || !policy.actions.length)) {
      ElMessage.warning('请填写委派命名空间及动作')
      return
    }
    const draft = upsert.find((item) => item.clusterId === policyCluster)
    if (draft) draft.delegationPolicy = policy
    else if (JSON.stringify(previous?.delegationPolicy ?? null) !== JSON.stringify(policy)) {
      upsert.push({ clusterId: policyCluster, expiresAt: previous?.expiresAt ?? null, delegationPolicy: policy })
    }
  }
  const remove = bindingDialog.existing.filter((binding) => !selected.has(binding.clusterId))
    .map((binding) => binding.id)
  if (upsert.length === 0 && remove.length === 0) { bindingDialog.visible = false; return }
  bindingDialog.saving = true
  try {
    await saveClusterRoleBindings(bindingDialog.userId, bindingDialog.revision, upsert, remove, bindingDialog.reason)
    bindingDialog.visible = false
    ElMessage.success('已更新集群管理员绑定')
    await refreshUserPage()
  } catch (error) {
    ElMessage.error(describeUsersError("集群管理员绑定", error))
  } finally {
    bindingDialog.saving = false
  }
}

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
  (user) => user.id === userForm.id && user.isBuiltin,
))

function resetUserForm(): void {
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
  userForm.mode = 'create'
  userForm.id = ''
  userForm.username = ''
  userForm.displayName = ''
  userForm.password = ''
  userForm.roleId = defaultUserRoleID()
  userForm.status = 'active'
  userForm.visible = true
}

function openEditUser(target: AuthUser): void {
  userForm.mode = 'edit'
  userForm.id = target.id
  userForm.username = target.username
  userForm.displayName = target.displayName ?? ''
  userForm.password = ''
  userForm.roleId = roles.value.some((role) => role.id === target.roleId)
    ? (target.roleId ?? defaultUserRoleID())
    : defaultUserRoleID()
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
  savingUser.value = true
  try {
    if (userForm.mode === 'create') {
      const req: CreateUserRequest = {
        username,
        displayName: userForm.displayName.trim() || undefined,
        password: userForm.password,
        roleId: userForm.roleId,
        status: userForm.status,
      }
      await createUser(req)
      ElMessage.success(`用户 ${username} 已创建`)
    } else {
      const patch: UpdateUserRequest = {
        displayName: userForm.displayName.trim(),
        roleId: userForm.roleId,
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
    await updateUser(target.id, { status: next })
    ElMessage.success(next === 'active' ? `已启用 ${target.username}` : `已停用 ${target.username}`)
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
    await ElMessageBox.confirm(`确定删除用户「${target.username}」？该操作不可恢复。`, '删除用户', {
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
  grantForm.scopeType=target.scopeType??'namespace';grantForm.permissions = (target.actions ?? target.permissions).slice()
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
      `确定撤销对「${target.principalId}」的授权委派？立即生效，集群侧 RBAC 回收在 P4.6 落地。`,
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
                <div class="muted small">密码以 argon2id 哈希落库，列表不回显任何口令。</div>
              </div>
              <el-button type="primary" :icon="Plus" @click="openCreateUser">创建用户</el-button>
            </div>
            <div class="row">
              <el-input v-model="userSearch.q" clearable maxlength="128" aria-label="搜索用户名或角色"
                placeholder="搜索用户名或角色" @keyup.enter="refreshUserPage" />
              <el-select v-model="userSearch.role" clearable aria-label="按角色筛选" placeholder="全部角色">
                <el-option label="平台管理员" value="admin" />
                <el-option label="集群管理员" value="cluster_admin" />
                <el-option label="普通用户" value="user" />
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
                    <span class="t mono">{{ target.username }}</span>
                    <span class="pill role">{{ target.displayRole === "cluster_admin" ? "集群管理员" : roleName(target.roleId) }}</span>
                    <span v-if="target.isBuiltin" class="pill">内置账号</span>
                    <span class="pill" :class="userStatusType(target.status)">{{ userStatusText(target.status) }}</span>
                    <span class="pill" :class="sourcePillClass(target.source)">{{ sourceLabel(target.source) }}</span>
                  </div>
                  <div class="muted meta">
                    <span>{{ target.displayName || '—' }}</span>
                    <template v-if="target.email">
                      <span class="faint">·</span>
                      <span class="mono faint">{{ target.email }}</span>
                    </template>
                    <span class="faint">·</span>
                    <span class="mono faint">{{ target.id }}</span>
                  </div>
                </div>
                <span class="faint small mono">创建于 {{ formatTime(target.createdAt) }}</span>
                <el-button v-if="target.status === 'active' && roleName(target.roleId) === 'user'"
                  size="small" text @click="openBindings(target)">管理集群</el-button>
                <el-button size="small" text :icon="Edit" @click="openEditUser(target)">编辑</el-button>
                <el-button
                  v-if="target.id !== currentUserId && !target.isBuiltin"
                  size="small"
                  text
                  :icon="target.status === 'disabled' ? Unlock : Lock"
                  @click="toggleUserStatus(target)"
                >
                  {{ target.status === 'disabled' ? '启用' : '停用' }}
                </el-button>
                <el-button
                  v-if="target.id !== currentUserId && !target.isBuiltin"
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
                <p class="muted small">在普通用户一行点击「管理集群」，选择该用户负责的集群。</p>
              </div>
              <div class="role-card">
                <div class="row role-head">
                  <span class="t">普通用户</span>
                  <span class="pill role">user</span>
                </div>
                <p class="muted small role-desc">在已授权的集群和资源范围内问诊、巡检或执行操作。</p>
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
                      grant.principalType === 'group' ? `@${grant.principalId}` : grant.principalId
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
    <el-dialog v-model="bindingDialog.visible" title="集群管理员绑定" width="min(540px, 95vw)">
      <p>{{ bindingDialog.username }} 可管理所选集群中的集群级资源和全部命名空间。</p>
      <el-select v-model="bindingDialog.selected" multiple filterable aria-label="管理集群" placeholder="选择要管理的集群">
        <el-option v-for="cluster in bindingDialog.clusters" :key="cluster.id" :value="cluster.id" :label="cluster.name" />
      </el-select>
      <el-form label-position="top">
        <el-form-item label="配置受限委派">
          <el-select v-model="bindingDialog.policyCluster" clearable placeholder="选择一个已勾选集群" @change="selectPolicyCluster">
            <el-option v-for="cluster in bindingDialog.clusters.filter(c => bindingDialog.selected.includes(c.id))"
              :key="cluster.id" :label="cluster.name" :value="cluster.id" />
          </el-select>
        </el-form-item>
        <template v-if="bindingDialog.selected.includes(bindingDialog.policyCluster)">
          <el-checkbox v-model="bindingDialog.policyEnabled">允许该集群管理员委派</el-checkbox>
          <p>修改或关闭现有委派范围会撤销该绑定下已签发的子授权。</p>
          <template v-if="bindingDialog.policyEnabled">
            <el-form-item label="命名空间">
              <el-input v-model="bindingDialog.policyNamespaces" placeholder="输入明确名称，用逗号分隔" />
            </el-form-item>
            <el-form-item label="允许的动作">
              <el-checkbox-group v-model="bindingDialog.policyActions">
                <el-checkbox value="read">读取</el-checkbox><el-checkbox value="logs">日志</el-checkbox>
                <el-checkbox value="operate">变更</el-checkbox><el-checkbox value="exec">Pod exec</el-checkbox>
              </el-checkbox-group>
            </el-form-item>
            <el-form-item label="最长有效期（天）">
              <el-input-number v-model="bindingDialog.policyDays" :min="1" :max="365" />
            </el-form-item>
          </template>
        </template>
      </el-form>
      <el-input v-model="bindingDialog.reason" aria-label="授权变更原因" placeholder="填写授权变更原因" maxlength="2048" />
      <template #footer>
        <el-button :disabled="bindingDialog.saving" @click="bindingDialog.visible = false">取消</el-button>
        <el-button type="primary" :loading="bindingDialog.saving" @click="submitBindings">保存</el-button>
      </template>
    </el-dialog>
    <el-dialog
      :model-value="userForm.visible"
      :title="userForm.mode === 'create' ? '创建用户' : '编辑用户'"
      width="440px"
      :close-on-click-modal="false"
      @update:model-value="(value: boolean) => !value && resetUserForm()"
      @closed="resetUserForm"
    >
      <el-form label-position="top" @submit.prevent="submitUser">
        <el-form-item label="用户名">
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
          <el-select v-model="userForm.roleId" :disabled="editingBuiltin" class="w-full" placeholder="选择角色">
            <el-option v-for="role in roles" :key="role.id" :label="role.name" :value="role.id" />
          </el-select>
        </el-form-item>
        <el-form-item label="状态">
          <el-switch
            v-model="userForm.status"
            :disabled="editingBuiltin"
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
          <el-button @click="resetUserForm">取消</el-button>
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
        <el-form-item label="集群"><el-select v-model="grantForm.clusterId" :disabled="grantForm.mode==='edit'"><el-option v-for="c in registered" :key="c.id" :value="c.id" :label="c.name"/></el-select></el-form-item>
        <el-form-item label="资源范围"><el-select v-model="grantForm.scopeType" @change="grantForm.permissions=['read']"><el-option label="命名空间内的资源" value="namespace"/><el-option label="集群级对象（不含命名空间内的资源）" value="cluster"/></el-select></el-form-item>
        <el-form-item v-if="grantForm.scopeType==='namespace'" label="命名空间"><el-input v-model="grantForm.namespacesText" placeholder="多个名称用逗号分隔；* 包含现在和未来全部命名空间" /></el-form-item>
        <el-form-item label="常用授权"><el-button v-for="(label,n) in ['只读诊断','普通变更','允许删除']" :key="label" @click="grantForm.permissions=['read',...(grantForm.scopeType==='namespace'?['logs']:[]),...(['operate','destroy'].slice(0,n))]">{{label}}</el-button></el-form-item>
        <p v-if="grantForm.scopeType === 'namespace'" class="form-hint">namespace 的 read 授权包含 Secret 读取资格；Agent 每次读取仍须用户确认。</p>
        <el-form-item label="允许的动作"><el-select v-model="grantForm.permissions" multiple><el-option v-for="a in (grantForm.scopeType==='cluster'?['read','operate','destroy','shell']:['read','logs','operate','destroy','exec','secret.read'])" :key="a" :value="a" :label="a"/></el-select></el-form-item>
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
</style>
